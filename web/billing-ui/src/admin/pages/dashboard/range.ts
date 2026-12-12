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
} from "#orba/lib/api/metrics"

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

// FORECAST_HORIZONS project forward from today, independent of the historical
// date range selector: days in days, months in calendar months, as the API
// reads "next".
export const FORECAST_HORIZONS = [
  { value: "30d", label: "Next 30 days" },
  { value: "90d", label: "Next 90 days" },
  { value: "6m", label: "Next 6 months" },
  { value: "12m", label: "Next 12 months" },
] as const

export type ForecastHorizon = (typeof FORECAST_HORIZONS)[number]["value"]

export const DEFAULT_FORECAST_HORIZON: ForecastHorizon = "30d"

// FORECAST_COMPARES select the baseline a forecast KPI compares against:
// the most recent window of matching duration ending now ("previous"), the
// exact same calendar period one year earlier ("year"), or disabled ("none").
export const FORECAST_COMPARES = ["previous", "year", "none"] as const

export type ForecastCompare = (typeof FORECAST_COMPARES)[number]

export const DEFAULT_FORECAST_COMPARE: ForecastCompare = "previous"

export const FORECAST_MEASURES = new Set([
  "expected_renewal_revenue",
  "expected_renewals",
  "expected_new_sales",
  "expected_new_sales_count",
  "expected_new_sales_daily_rate",
  "expected_new_sales_trend",
  "renewals_due",
  "scheduled_renewal_loss",
  "expected_renewal_loss",
  "expected_cancel_rate",
  "expected_rebill_rate",
  "expected_involuntary_rate",
  "scheduled_mrr",
  "scheduled_revenue",
])

export function forecastHorizonFromParams(
  params: URLSearchParams
): ForecastHorizon {
  const raw = params.get("forecast")
  return FORECAST_HORIZONS.some((h) => h.value === raw)
    ? (raw as ForecastHorizon)
    : DEFAULT_FORECAST_HORIZON
}

// withForecastHorizon is params showing horizon; the default leaves no trace.
export function withForecastHorizon(
  params: URLSearchParams,
  horizon: ForecastHorizon
): URLSearchParams {
  const p = new URLSearchParams(params)
  if (horizon === DEFAULT_FORECAST_HORIZON) p.delete("forecast")
  else p.set("forecast", horizon)
  return p
}

export function forecastCompareFromParams(
  params: URLSearchParams
): ForecastCompare {
  const raw = params.get("forecast_compare")
  return FORECAST_COMPARES.some((c) => c === raw)
    ? (raw as ForecastCompare)
    : DEFAULT_FORECAST_COMPARE
}

// withForecastCompare is params showing forecast comparison; the default
// ("previous") leaves no trace.
export function withForecastCompare(
  params: URLSearchParams,
  compare: ForecastCompare
): URLSearchParams {
  const p = new URLSearchParams(params)
  if (compare === DEFAULT_FORECAST_COMPARE) p.delete("forecast_compare")
  else p.set("forecast_compare", compare)
  return p
}

export function forecastRange(horizon: ForecastHorizon): MetricsRange {
  return { next: horizon }
}

// forecastGrain picks an idiomatic time bucket for each forward horizon:
// daily over 30 days, weekly over 90 days, and monthly over 6 or 12 months.
export function forecastGrain(
  horizon: ForecastHorizon
): "day" | "week" | "month" {
  switch (horizon) {
    case "30d":
      return "day"
    case "90d":
      return "week"
    case "6m":
    case "12m":
      return "month"
  }
}

export function isForecastHeading(widget: Widget): boolean {
  return widget.viz === "heading" && widget.id === "section-forecast"
}

// isForecastWidget reports whether a widget renders a forward-looking
// projection that belongs in the Forecast section and follows its horizon
// rather than the historical past-date selector.
export function isForecastWidget(widget: Widget): boolean {
  if (widget.viz === "heading") return false
  if (widget.viz === "forecast") return true
  if (widget.query.range?.next) return true
  const measures = widget.query.measures ?? []
  return measures.length > 0 && measures.every((m) => FORECAST_MEASURES.has(m))
}

// splitDashboardWidgets partitions a board into its historical widgets, its
// forward-looking forecast widgets, and the forecast section heading (if any).
export function splitDashboardWidgets(widgets: Widget[]): {
  historical: Widget[]
  forecast: Widget[]
  forecastHeading: Widget | null
} {
  const historical: Widget[] = []
  const forecast: Widget[] = []
  let forecastHeading: Widget | null = null
  for (const w of widgets) {
    if (isForecastHeading(w)) forecastHeading = w
    else if (isForecastWidget(w)) forecast.push(w)
    else historical.push(w)
  }
  return { historical, forecast, forecastHeading }
}

// splitDashboardSections further divides historical widgets around the forecast
// section based on grid Y position: leading widgets (Overview KPIs at the top)
// render above Forecast, while trailing widgets (charts, Retention, Plans,
// Payment health) render below Forecast. When Forecast starts at the top (e.g.
// saved legacy layouts), leading is empty and all historical widgets trail.
export function splitDashboardSections(widgets: Widget[]): {
  leading: Widget[]
  forecast: Widget[]
  forecastHeading: Widget | null
  trailing: Widget[]
} {
  const { historical, forecast, forecastHeading } =
    splitDashboardWidgets(widgets)
  if (forecast.length === 0) {
    return { leading: [], forecast, forecastHeading, trailing: historical }
  }
  const forecastTopY = forecastHeading
    ? forecastHeading.grid.y
    : forecast.reduce((min, w) => Math.min(min, w.grid.y), Infinity)
  const leading: Widget[] = []
  const trailing: Widget[] = []
  for (const w of historical) {
    if (w.grid.y < forecastTopY) leading.push(w)
    else trailing.push(w)
  }
  return { leading, forecast, forecastHeading, trailing }
}

export interface CalendarRange {
  from: string
  to: string
}

export type DashboardRange = { preset: string } | CalendarRange

const DATE = /^\d{4}-\d{2}-\d{2}$/
const RELATIVE_RANGE = /^([1-9]\d*)([dwmy])$/
const RELATIVE_MAX: Record<string, number> = {
  d: 3650,
  w: 520,
  m: 120,
  y: 10,
}

const validDate = (s: string | null): s is string =>
  !!s && DATE.test(s) && !Number.isNaN(Date.parse(`${s}T00:00:00Z`))

const validRelativeRange = (s: string | null): s is string => {
  if (!s) return false
  const m = RELATIVE_RANGE.exec(s)
  if (!m) return false
  const count = Number(m[1])
  return count >= 1 && count <= RELATIVE_MAX[m[2]]
}

export function rangeFromParams(params: URLSearchParams): DashboardRange {
  const from = params.get("from")
  const to = params.get("to")
  if (validDate(from) && validDate(to)) {
    return from <= to ? { from, to } : { from: to, to: from }
  }
  const raw = params.get("range")?.trim() ?? null
  if (RANGE_PRESETS.some((p) => p.value === raw)) return { preset: raw! }
  if (validRelativeRange(raw)) return { preset: raw }
  return { preset: DEFAULT_PRESET }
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

function todayUTC(now: Date, timeZone?: string): Date {
  if (timeZone) {
    const [y, m, d] = calendarDate(now.toISOString(), timeZone)
      .split("-")
      .map(Number)
    return new Date(Date.UTC(y, m - 1, d))
  }
  return new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate())
  )
}

// forecastDates is the forward horizon as inclusive calendar dates starting
// today (in timeZone when given, else UTC), matching how the API resolves
// "next".
export function forecastDates(
  horizon: ForecastHorizon | string,
  now = new Date(),
  timeZone?: string
): CalendarRange {
  const [, n, unit] = /^(\d+)([dwmy])$/.exec(horizon) ?? ["", "30", "d"]
  const count = Number(n)
  const start = todayUTC(now, timeZone)
  const end = new Date(start)
  if (unit === "d") end.setUTCDate(end.getUTCDate() + count - 1)
  if (unit === "w") end.setUTCDate(end.getUTCDate() + 7 * count - 1)
  if (unit === "m") {
    end.setUTCMonth(end.getUTCMonth() + count)
    end.setUTCDate(end.getUTCDate() - 1)
  }
  if (unit === "y") {
    end.setUTCFullYear(end.getUTCFullYear() + count)
    end.setUTCDate(end.getUTCDate() - 1)
  }
  return { from: utcDate(start), to: utcDate(end) }
}

// shiftYearBack moves a YYYY-MM-DD calendar date back one year, clamping leap
// day (Feb 29) to Feb 28 in non-leap years rather than spilling into March.
export function shiftYearBack(isoDate: string): string {
  const [y, m, d] = isoDate.split("-").map(Number)
  const targetYear = y - 1
  const maxDay = new Date(Date.UTC(targetYear, m, 0)).getUTCDate()
  return utcDate(new Date(Date.UTC(targetYear, m - 1, Math.min(d, maxDay))))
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
const GRAINS = ["hour", "day", "week", "month", "quarter", "year"]
const GRAIN_DAYS: Record<string, number> = {
  hour: 1 / 24,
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
// change is measured against, its products, and an optional PSP filter.
export interface DashboardView extends ProductView {
  range: DashboardRange
  forecastHorizon?: ForecastHorizon
  forecastRange?: CalendarRange
  forecastCompare?: ForecastCompare
  dates?: CalendarRange
  timezone?: string
  currency?: string
  compare?: Compare
  psp?: string
}

// widgetQuery is the query a widget runs on a dashboard showing view, as
// the registry says its measures take the view's currency and products;
// onPage, it is read in its page's batch, whose server applies both.
// Forecast widgets follow the independent forward horizon and never inherit
// the historical range or historical comparison selector.
export function widgetQuery(
  widget: Widget,
  view: DashboardView,
  registry: Registry,
  onPage = false
): QueryMetricsParams {
  if (isForecastWidget(widget)) {
    const horizon = view.forecastHorizon ?? DEFAULT_FORECAST_HORIZON
    const query: QueryMetricsParams = widget.fixed_range
      ? { ...widget.query, compare: undefined }
      : {
          ...widget.query,
          compare: undefined,
          range: forecastRange(horizon),
          ...(widget.query.by?.includes("time")
            ? { grain: forecastGrain(horizon) }
            : {}),
        }
    if (onPage) return query
    return productScoped(
      inCurrency(query, view.currency, registry),
      view,
      registry
    )
  }
  const query: QueryMetricsParams = widget.fixed_range
    ? { ...widget.query }
    : {
        ...widget.query,
        range: metricsRange(view.range),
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

// rangeDays is how many days range spans, today included.
export function rangeDays(range: DashboardRange, now = new Date()): number {
  const { from, to } = rangeDates(range, now)
  return Math.round((Date.parse(to) - Date.parse(from)) / dayMs) + 1
}

export type ForecastCollectedView = Pick<
  DashboardView,
  "forecastCompare" | "timezone"
> & {
  forecastHorizon?: string
  forecastRange?: CalendarRange
}

function normalizedCalendarRange(range: CalendarRange): CalendarRange {
  return range.from <= range.to ? range : { from: range.to, to: range.from }
}

function calendarRangeDays(range: CalendarRange): number {
  const { from, to } = normalizedCalendarRange(range)
  return (
    Math.round(
      (Date.parse(`${to}T00:00:00Z`) - Date.parse(`${from}T00:00:00Z`)) / dayMs
    ) + 1
  )
}

// collectedQuery is what renewals or new sales brought over the forecast
// comparison baseline: the most recent matching duration ending now
// ("previous"), the exact same calendar period one year earlier ("year"), or
// null when comparison is disabled ("none").
export function collectedQuery(
  view: ForecastCollectedView,
  currency?: string,
  kind: "renewal" | "initial" = "renewal",
  now = new Date(),
  unit: "money" | "count" = "money"
): QueryMetricsParams | null {
  const compare = view.forecastCompare ?? DEFAULT_FORECAST_COMPARE
  if (compare === "none") return null

  const horizon = view.forecastHorizon ?? DEFAULT_FORECAST_HORIZON
  let range: MetricsRange
  if (compare === "year") {
    const forward = view.forecastRange
      ? normalizedCalendarRange(view.forecastRange)
      : forecastDates(horizon, now, view.timezone)
    range = {
      from: shiftYearBack(forward.from),
      to: shiftYearBack(forward.to),
    }
  } else if (view.forecastRange) {
    range = { last: `${calendarRangeDays(view.forecastRange)}d` }
  } else {
    range = { last: horizon }
  }

  if (unit === "count") {
    return {
      measures: ["payments"],
      range,
      filters: {
        kind: [kind],
        payment_kind: ["sale"],
        ...(currency ? { currency: [currency] } : {}),
      },
    }
  }

  return {
    measures: ["cash"],
    range,
    filters: {
      kind: [kind],
      cash_kind: ["payment"],
      ...(currency ? { currency: [currency] } : {}),
    },
  }
}

const UNIT_LABELS: Record<string, [string, string]> = {
  d: ["day", "days"],
  w: ["week", "weeks"],
  m: ["month", "months"],
  y: ["year", "years"],
}

// forecastSpanLabel formats a forward horizon or custom calendar range as a
// human-readable span ("30 days", "45 days", "6 months", "1 day").
export function forecastSpanLabel(
  window: ForecastHorizon | string | CalendarRange
): string {
  if (typeof window !== "string") {
    const days = calendarRangeDays(window)
    return `${days} ${days === 1 ? "day" : "days"}`
  }
  const m = /^(\d+)([dwmy])$/.exec(window)
  if (!m) return "30 days"
  const count = Number(m[1])
  const [singular, plural] = UNIT_LABELS[m[2]]
  return `${count} ${count === 1 ? singular : plural}`
}

const FORECAST_COMPARE_PREVIOUS_LABELS: Partial<Record<string, string>> = {
  "30d": "vs last 30 days",
  "90d": "vs last 90 days",
  "6m": "vs last 6 months",
  "12m": "vs last 12 months",
}

// forecastCompareOptionLabel formats one Forecast comparison selector option
// for the active forward horizon or custom range.
export function forecastCompareOptionLabel(
  compare: ForecastCompare,
  window: ForecastHorizon | string | CalendarRange = DEFAULT_FORECAST_HORIZON
): string {
  if (compare === "none") return "No comparison"
  if (compare === "year") return "vs same period last year"
  if (typeof window === "string" && FORECAST_COMPARE_PREVIOUS_LABELS[window])
    return FORECAST_COMPARE_PREVIOUS_LABELS[window]!
  return `vs last ${forecastSpanLabel(window)}`
}

// forecastComparisonWhen formats the comparison baseline label (`when` prop)
// for ForecastViz ("in renewals collected last 30 days", "in new sales
// collected same period last year"), or null when comparison is disabled.
export function forecastComparisonWhen(
  window: ForecastHorizon | string | CalendarRange,
  compare: ForecastCompare = DEFAULT_FORECAST_COMPARE,
  kind: "renewal" | "initial" = "renewal"
): string | null {
  if (compare === "none") return null
  const what =
    kind === "initial" ? "in new sales collected" : "in renewals collected"
  if (compare === "year") return `${what} same period last year`
  return `${what} last ${forecastSpanLabel(window)}`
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

// DAILY_RATE_MEASURES are rolling daily rate series that plot at daily grain on
// ranges up to half a year (matching daily cash sparklines) rather than weekly.
const DAILY_RATE_MEASURES = new Set(["committed_nrr"])

// sparkQuery is a kpi's query by time: a level at each day, a flow each
// day's, a rate each week's (each day's over a week or less, each month's
// past half a year); rolling daily rate measures stay daily up to half a year;
// a tile of a day or less draws its last 30 days by day.
export function sparkQuery(
  query: QueryMetricsParams,
  rate = false
): QueryMetricsParams {
  const last = query.range?.last ?? ""
  const short = /^\d+h$/.test(last) || last === "1d"
  const days = short ? 30 : queryDays(query)
  const dailyRate =
    query.measures.length > 0 &&
    query.measures.every((m) => DAILY_RATE_MEASURES.has(m))
  const grain = dailyRate
    ? days <= 183
      ? "day"
      : "month"
    : rate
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

// chartDropsPsp reports when a KPI's paired chart measure cannot accept an
// active PSP filter that the primary query honors, preventing an unfiltered
// All-PSPs sparkline from rendering beneath a single-PSP headline.
export function chartDropsPsp(
  query: QueryMetricsParams,
  chart: WidgetChart | null | undefined,
  registry: Pick<Registry, "loaded" | "dims">
): boolean {
  if (!chart || !registry.loaded || !query.filters?.psp?.length) return false
  return (
    registry.dims(query.measures).includes("psp") &&
    !registry.dims(chart.measures).includes("psp")
  )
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
