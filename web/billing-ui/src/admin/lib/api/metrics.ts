// Metrics and dashboard API; types mirror the Go handlers.
import type {
  DashboardProfile,
  DisputeStanding,
  ListPage,
  RevenueReport,
  MetricsBatchAnswer,
  MetricsPage,
  MetricsSchema,
  PSPKnownThrough,
} from "#orck/client/generated/wire"
import type { AdminClient } from "./client"

export type {
  DashboardProfile,
  DisputeStanding,
  MetricsBatchAnswer,
  MetricsMeasure,
  MetricsPage,
  MetricsPageAnswer,
  MetricsPageProduct,
  MetricsSchema,
  MetricsThreshold,
  PSPKnownThrough,
  RevenueReport,
  RevenueReportLine,
} from "#orck/client/generated/wire"

export interface MetricsRange {
  from?: string
  to?: string
  // Relative trailing window ending today ("7d", "12w", "6m", "1y") —
  // mutually exclusive with from/to; saved widgets prefer it.
  last?: string
  // A window starting today (what is scheduled ahead), like last.
  next?: string
}

export interface OrderTerm {
  measure?: string
  dimension?: string
  dir?: "asc" | "desc"
}

// A saved widget's query reads back with null filters and limit, and ""
// for no comparison.
export interface QueryMetricsParams {
  measures: string[]
  by?: string[]
  grain?: string
  range: MetricsRange
  filters?: Record<string, string[]> | null
  order?: OrderTerm[]
  limit?: number | null
  compare?: Compare | ""
}

// MetricsBatchParams asks a page's reads at once (POST /v1/metrics/batch).
export interface MetricsBatchParams {
  page: MetricsPage | null
  queries: { id: string; query: QueryMetricsParams }[]
}

// Compare is the window a change is measured against.
export type Compare = "previous_period" | "previous_year"

export interface MetricsColumn {
  name: string
  kind: "time" | "dimension" | "measure"
  unit?: string
  // period is what a measure's rates read when not the result's range: the
  // expected rates read the three months before it.
  period?: { from: string; to: string }
}

export type MetricsCell = string | number | null

export interface MetricsResult {
  grain?: string
  // The merchant's accounting timezone: each time cell is the instant its
  // bucket starts there.
  timezone?: string
  range: { from: string; to: string }
  columns: MetricsColumn[]
  rows: MetricsCell[][]
  compare_range?: { from: string; to: string }
  compare_rows?: MetricsCell[][]
  // Each PSP's known-through. When set, known_through is where the result
  // turns incomplete: a figure's as-of, and where a series' total is null.
  freshness?: PSPKnownThrough[]
  known_through?: string | null
}

// A kpi is a tile's value, its change and a sparkline; a forecast is a
// figure over its range and the money of the query's other measures that
// reaches it; a breakdown is a count's total and its count at each value of
// one dimension; a matrix a measure by two dimensions, rows then columns; a
// heading is a section title and programs the dispute program standings,
// both with no query.
export type WidgetViz =
  | "kpi"
  | "forecast"
  | "breakdown"
  | "stat"
  | "line"
  | "area"
  | "bar"
  | "donut"
  | "table"
  | "cohort"
  | "matrix"
  | "funnel"
  | "heading"
  | "programs"

// queryless: a viz that draws no metrics query.
export const queryless = (viz: WidgetViz) =>
  viz === "heading" || viz === "programs"

// CHART_VIZ are the vizzes a widget with a query may take.
export const CHART_VIZ: WidgetViz[] = [
  "kpi",
  "forecast",
  "breakdown",
  "stat",
  "line",
  "area",
  "bar",
  "donut",
  "table",
  "cohort",
  "matrix",
  "funnel",
]

export interface WidgetGrid {
  x: number
  y: number
  w: number
  h: number
}

// WidgetChart is what a kpi draws each day of its range when that is not
// its own figure by day: a count beside a rate.
export interface WidgetChart {
  measures: string[]
  // by are the dimensions it draws apart, besides time.
  by: string[] | null
  filters: Record<string, string[]> | null
  // label says what it draws.
  label: string
}

export interface Widget {
  id: string
  title: string
  viz: WidgetViz
  query: QueryMetricsParams
  // chart, on a kpi, replaces its figure by day in the sparkline and the
  // tile opened large.
  chart?: WidgetChart | null
  grid: WidgetGrid
  // fixed_range keeps the query's own range; other widgets follow the
  // dashboard's range picker.
  fixed_range: boolean
}

export interface Dashboard {
  widgets: Widget[]
  is_default: boolean
  // profile is what the default layout was built for; null on a saved one.
  profile?: DashboardProfile | null
  updated_at?: string | null
  updated_by?: string | null
}

export function createMetrics(client: AdminClient) {
  const { api, lines } = client
  // A page's queries in one request, each answer passed on as it arrives.
  const metricsBatch = (
    params: MetricsBatchParams,
    answer: (line: MetricsBatchAnswer) => void,
    signal?: AbortSignal
  ) =>
    lines<MetricsBatchAnswer>(
      "/metrics/batch",
      { method: "POST", body: params, signal },
      answer
    )
  const metricsQuery = (query: QueryMetricsParams, signal?: AbortSignal) =>
    api<MetricsResult>("/metrics/query", {
      method: "POST",
      body: query,
      signal,
    })

  const getDashboard = (signal?: AbortSignal) =>
    api<Dashboard>("/metrics/dashboard", { signal })

  const getMetricsSchema = (signal?: AbortSignal) =>
    api<MetricsSchema>("/metrics/schema", { signal })

  const putDashboard = (widgets: Widget[]) =>
    api<Dashboard>("/merchant/dashboard", { method: "PUT", body: { widgets } })

  // Each card PSP's standing in the dispute programs for the month holding
  // at (now when absent).
  const listDisputePrograms = (at?: string, signal?: AbortSignal) =>
    api<ListPage<DisputeStanding>>(
      `/metrics/dispute-programs${at ? `?at=${encodeURIComponent(at)}` : ""}`,
      { signal }
    )

  // An accounting month's revenue figures (YYYY-MM).
  const getRevenueReport = (month: string, signal?: AbortSignal) =>
    api<RevenueReport>(
      `/metrics/revenue-report?month=${encodeURIComponent(month)}`,
      { signal }
    )

  return {
    metricsQuery,
    metricsBatch,
    getDashboard,
    getMetricsSchema,
    putDashboard,
    listDisputePrograms,
    getRevenueReport,
  }
}
