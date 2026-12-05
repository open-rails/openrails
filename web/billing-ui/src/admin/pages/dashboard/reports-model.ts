// The Reports page's tables, built from metrics queries over the dashboard's
// range: subscribers gained and lost by day, renewals paid and churn by month, in
// the merchant's accounting timezone, and the explorer's table of any query.
import type {
  MetricsCell,
  QueryMetricsParams,
  MetricsResult,
  RevenueReport,
  RevenueReportLine,
} from "#orck/admin/lib/api/metrics"
import {
  addDecimals,
  currencyScale,
  parseAmount,
} from "#orck/admin/lib/format"

import { calendarDate, metricsRange, type DashboardRange } from "./range"

// MAX_DAYS is the most days the daily report covers (the API's bucket limit).
export const MAX_DAYS = 400

export function dailyQuery(range: DashboardRange): QueryMetricsParams {
  return {
    measures: [
      "subscribers_gained",
      "subscribers_lost",
      "subscriber_net_change",
    ],
    by: ["time"],
    grain: "day",
    range: metricsRange(range),
  }
}

// renewalsQuery is the renewals paid (at the first try or after retries)
// by the month they came due: the cycles the renewal rates read, whether or
// not a payment of OpenRails' records them.
export function renewalsQuery(range: DashboardRange): QueryMetricsParams {
  return {
    measures: ["rebills"],
    by: ["time"],
    grain: "month",
    range: metricsRange(range),
    filters: { outcome: ["approved", "recovered"] },
  }
}

export function churnQuery(range: DashboardRange): QueryMetricsParams {
  return {
    measures: ["cancellations", "subscriber_churn_rate"],
    by: ["time"],
    grain: "month",
    range: metricsRange(range),
  }
}

export interface DailyRow {
  // date is the day in the result's timezone, YYYY-MM-DD.
  date: string
  // started: customers who gained MRR from none (new or back); canceled:
  // those who lost all of it; net: every change, imports and corrections too.
  started: number | null
  canceled: number | null
  net: number | null
}

export interface MonthlyRow {
  // month is the month in the result's timezone, YYYY-MM.
  month: string
  // renewals: those paid that came due in the month.
  renewals: number | null
  canceled: number | null
  // churn is null for a month that began with no subscriptions.
  churn: number | null
}

const numberCell = (cell: MetricsCell | undefined) =>
  cell == null ? null : Number(cell)

// cellsByBucket keys each row's measures by its time bucket.
function cellsByBucket(
  result: MetricsResult
): Map<string, Record<string, MetricsCell>> {
  const time = result.columns.findIndex((c) => c.kind === "time")
  const out = new Map<string, Record<string, MetricsCell>>()
  for (const row of result.rows) {
    const cells: Record<string, MetricsCell> = {}
    result.columns.forEach((c, i) => {
      cells[c.name] = row[i]
    })
    out.set(String(row[time]), cells)
  }
  return out
}

// dailyRows is the daily report, oldest day first.
export function dailyRows(result: MetricsResult): DailyRow[] {
  return [...cellsByBucket(result)].map(([bucket, cells]) => ({
    date: calendarDate(bucket, result.timezone),
    started: numberCell(cells.subscribers_gained),
    canceled: numberCell(cells.subscribers_lost),
    net: numberCell(cells.subscriber_net_change),
  }))
}

// monthlyRows joins renewals with cancellations and churn, oldest month first.
export function monthlyRows(
  renewals: MetricsResult,
  churn: MetricsResult
): MonthlyRow[] {
  const paid = cellsByBucket(renewals)
  const lost = cellsByBucket(churn)
  const buckets = [...new Set([...paid.keys(), ...lost.keys()])].sort()
  const zone = renewals.timezone ?? churn.timezone
  return buckets.map((bucket) => {
    return {
      month: calendarDate(bucket, zone).slice(0, 7),
      renewals: numberCell(paid.get(bucket)?.rebills),
      canceled: numberCell(lost.get(bucket)?.cancellations),
      churn: numberCell(lost.get(bucket)?.subscriber_churn_rate),
    }
  })
}

export const dailyCsv = (rows: DailyRow[]) => ({
  header: ["date", "new_subscribers", "churned_subscribers", "net_change"],
  rows: rows.map((r) => [
    r.date,
    r.started ?? "",
    r.canceled ?? "",
    r.net ?? "",
  ]),
})

// resultCsv is any result as a table: its columns, then its rows.
export const resultCsv = (result: MetricsResult) => ({
  header: result.columns.map((c) => c.name),
  rows: result.rows,
})

export const monthlyCsv = (rows: MonthlyRow[]) => ({
  header: ["month", "renewals", "cancellations", "subscriber_churn_rate"],
  rows: rows.map((r) => [
    r.month,
    r.renewals ?? "",
    r.canceled ?? "",
    r.churn ?? "",
  ]),
})

// REVENUE_FIGURES are a revenue report's figures in their columns' order.
export const REVENUE_FIGURES: RevenueReportLine["figure"][] = [
  "subscription_revenue",
  "one_time_revenue",
  "usage_revenue",
  "breakage_revenue",
  "refunds",
  "chargebacks",
  "revenue_adjustments",
  "deferred_revenue_opening",
  "deferred_revenue_closing",
  "credit_opening",
  "credit_closing",
  "credits_sold",
  "usage_owed_opening",
  "usage_owed_closing",
]

// The figures that add up to net revenue.
const NET_FIGURES = REVENUE_FIGURES.slice(0, 7)

export interface RevenueRow {
  currency: string
  product: string | null
  figures: Partial<Record<RevenueReportLine["figure"], string>>
  net: string
}

// revenueRows pivots a report into one row per currency and product.
export function revenueRows(report: RevenueReport): RevenueRow[] {
  const rows = new Map<string, RevenueRow>()
  for (const line of report.lines) {
    const key = `${line.currency}|${line.product_id ?? ""}`
    let row = rows.get(key)
    if (!row) {
      row = {
        currency: line.currency,
        product: line.product_id,
        figures: {},
        net: "0",
      }
      rows.set(key, row)
    }
    const sum = addDecimals(row.figures[line.figure] ?? "0", line.amount)
    if (sum === null)
      throw new Error(
        `${line.currency} amount ${line.amount} cannot be summed exactly`
      )
    row.figures[line.figure] = sum
    if (NET_FIGURES.includes(line.figure)) {
      const nextNet = addDecimals(row.net, line.amount)
      if (nextNet === null)
        throw new Error(
          `${line.currency} amount ${line.amount} cannot be summed exactly`
        )
      row.net = nextNet
    }
  }
  return [...rows.values()]
}

// revenueDecimal is an exact major-unit decimal; an amount that cannot be
// written exactly aborts the export rather than writing a wrong figure.
export function revenueDecimal(amount: string, currency: string): string {
  const scale = currencyScale(currency)
  const decimal = scale === undefined ? null : parseAmount(amount, scale)
  if (decimal === null)
    throw new Error(`${currency} amount ${amount} cannot be exported exactly`)
  return decimal
}

// revenueCsv is a report's CSV: a row per currency and product, a column per
// figure and net revenue, in major units.
export function revenueCsv(report: RevenueReport) {
  return {
    header: [
      "month",
      "currency",
      "product_id",
      ...REVENUE_FIGURES,
      "net_revenue",
    ],
    rows: revenueRows(report).map((row) => [
      report.month,
      row.currency,
      row.product ?? "",
      ...REVENUE_FIGURES.map((f) =>
        revenueDecimal(row.figures[f] ?? "0", row.currency)
      ),
      revenueDecimal(row.net, row.currency),
    ]),
  }
}

// recentMonths are the last n accounting months (YYYY-MM), newest first:
// months in timeZone, the accounting one.
export function recentMonths(
  n: number,
  timeZone: string,
  now = new Date()
): string[] {
  const [year, month] = calendarDate(now.toISOString(), timeZone)
    .split("-")
    .map(Number)
  const out: string[] = []
  for (let i = 0; i < n; i++) {
    const d = new Date(Date.UTC(year, month - 1 - i, 1))
    out.push(
      `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`
    )
  }
  return out
}
