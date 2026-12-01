// The Reports page's tables, built from metrics queries over the dashboard's
// range: subscribers gained and lost by day, renewals paid and churn by month, in
// the merchant's accounting timezone, and the explorer's table of any query.
import type {
  MetricsCell,
  QueryMetricsParams,
  MetricsResult,
} from "#orck/admin/lib/api/metrics"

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
