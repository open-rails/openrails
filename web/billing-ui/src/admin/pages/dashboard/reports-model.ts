// The Reports page's tables, built from metrics queries over the dashboard's
// range: subscribers gained and lost by day, and renewals paid and churn by
// month, in the merchant's accounting timezone.
import type {
  MetricsCell,
  MetricsPageProduct,
  QueryMetricsParams,
  MetricsResult,
  RevenueReport,
  RevenueReportLine,
} from "#orba/lib/api/metrics"
import {
  addDecimals,
  currencyScale,
  parseAmount,
} from "#orba/lib/format"

import {
  calendarDate,
  metricsRange,
  type CalendarRange,
  type DashboardRange,
} from "./range"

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

function rangeDatesInZone(
  range: DashboardRange,
  now: Date,
  timeZone: string
): CalendarRange {
  if ("from" in range) return range
  const [y, m, d] = calendarDate(now.toISOString(), timeZone)
    .split("-")
    .map(Number)
  const today = new Date(Date.UTC(y, m - 1, d))
  const [, n, unit] = /^(\d+)([dwmy])$/.exec(range.preset) ?? ["", "30", "d"]
  const count = Number(n)
  const start = new Date(Date.UTC(y, m - 1, d + 1))
  if (unit === "d") start.setUTCDate(start.getUTCDate() - count)
  if (unit === "w") start.setUTCDate(start.getUTCDate() - 7 * count)
  if (unit === "m") start.setUTCMonth(start.getUTCMonth() - count)
  if (unit === "y") start.setUTCFullYear(start.getUTCFullYear() - count)
  return {
    from: start.toISOString().slice(0, 10),
    to: today.toISOString().slice(0, 10),
  }
}

// monthlyRange snaps range to full calendar month boundaries in timeZone so
// monthly buckets never silently truncate an opening month or compound an
// in-progress current month's churn rate as a sub-month fraction.
export function monthlyRange(
  range: DashboardRange,
  dates?: CalendarRange,
  now = new Date(),
  timeZone = "UTC"
): CalendarRange {
  const base =
    "from" in range ? range : (dates ?? rangeDatesInZone(range, now, timeZone))
  const [sy, sm] = base.from.split("-").map(Number)
  const [ey, em] = base.to.split("-").map(Number)
  const lastDay = new Date(Date.UTC(ey, em, 0)).getUTCDate()
  return {
    from: `${String(sy).padStart(4, "0")}-${String(sm).padStart(2, "0")}-01`,
    to: `${String(ey).padStart(4, "0")}-${String(em).padStart(2, "0")}-${String(lastDay).padStart(2, "0")}`,
  }
}

// isCurrentMonth reports whether YYYY-MM is the in-progress calendar month in
// timeZone.
export function isCurrentMonth(
  month: string,
  timeZone = "UTC",
  now = new Date()
): boolean {
  return month === calendarDate(now.toISOString(), timeZone).slice(0, 7)
}

// renewalsQuery is the renewals paid (at the first try or after retries)
// by the month they came due: the cycles the renewal rates read, whether or
// not a payment of OpenRails' records them.
export function renewalsQuery(
  range: DashboardRange,
  dates?: CalendarRange,
  timeZone?: string,
  psp?: string
): QueryMetricsParams {
  return {
    measures: ["rebills"],
    by: ["time"],
    grain: "month",
    range: monthlyRange(range, dates, undefined, timeZone),
    filters: {
      outcome: ["approved", "recovered"],
      ...(psp ? { psp: [psp] } : {}),
    },
  }
}

const REAL_END_REASONS = [
  "user",
  "merchant",
  "dunning_exhausted",
  "unpaid_cutoff",
  "chargeback",
  "refund",
  "provider_ended",
  "unknown",
]

// cancellationsQuery counts non-reversed customer/provider cancellations,
// excluding tier-upgrade replacement cancels and abandoned first checkouts.
export function cancellationsQuery(
  range: DashboardRange,
  dates?: CalendarRange,
  timeZone?: string,
  psp?: string
): QueryMetricsParams {
  return {
    measures: ["cancellations"],
    by: ["time"],
    grain: "month",
    range: monthlyRange(range, dates, undefined, timeZone),
    filters: {
      reversed: ["false"],
      end_reason: REAL_END_REASONS,
      ...(psp ? { psp: [psp] } : {}),
    },
  }
}

export function churnQuery(
  range: DashboardRange,
  dates?: CalendarRange,
  timeZone?: string,
  psp?: string
): QueryMetricsParams {
  return {
    measures: ["subscriber_churn_rate"],
    by: ["time"],
    grain: "month",
    range: monthlyRange(range, dates, undefined, timeZone),
    ...(psp ? { filters: { psp: [psp] } } : {}),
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

export interface DailyTotals {
  started: number | null
  canceled: number | null
  net: number | null
  partial: boolean
  missingDays: number
}

// dailyTotals sums all non-null days per column so a trailing day awaiting
// provider data produces a clearly marked partial total instead of blanking
// the entire footer row. A column stays null only when every day is null.
export function dailyTotals(rows: DailyRow[]): DailyTotals {
  let started: number | null = null
  let canceled: number | null = null
  let net: number | null = null
  let missingDays = 0
  for (const r of rows) {
    if (r.started !== null) started = (started ?? 0) + r.started
    if (r.canceled !== null) canceled = (canceled ?? 0) + r.canceled
    if (r.net !== null) net = (net ?? 0) + r.net
    if (r.started === null || r.canceled === null || r.net === null) {
      missingDays++
    }
  }
  const hasAny = started !== null || canceled !== null || net !== null
  return {
    started,
    canceled,
    net,
    partial: missingDays > 0 && hasAny,
    missingDays,
  }
}

// monthlyRows joins renewals with cancellations and churn, oldest month first.
export function monthlyRows(
  renewals: MetricsResult,
  churn: MetricsResult,
  cancellations?: MetricsResult
): MonthlyRow[] {
  const paid = cellsByBucket(renewals)
  const lost = cellsByBucket(churn)
  const canceled = cancellations ? cellsByBucket(cancellations) : lost
  const buckets = [
    ...new Set([...paid.keys(), ...lost.keys(), ...canceled.keys()]),
  ].sort()
  const zone = renewals.timezone ?? churn.timezone ?? cancellations?.timezone
  return buckets.map((bucket) => {
    return {
      month: calendarDate(bucket, zone).slice(0, 7),
      renewals: numberCell(paid.get(bucket)?.rebills),
      canceled: numberCell(canceled.get(bucket)?.cancellations),
      churn: numberCell(lost.get(bucket)?.subscriber_churn_rate),
    }
  })
}

export interface MonthlyCutoffNotice {
  renewalsThrough: string
  churnThrough: string
  label: string
}

function resultKnownDay(
  result: MetricsResult | undefined,
  timeZone: string
): string | null {
  if (!result) return null
  if (result.known_through) {
    return calendarDate(result.known_through, timeZone)
  }
  const syncedDates = (result.freshness ?? [])
    .filter((f) => f.has_data && Boolean(f.known_through))
    .map((f) => calendarDate(f.known_through!, timeZone))
    .sort()
  return syncedDates.at(-1) ?? null
}

function formatShortDay(isoDate: string): string {
  return new Date(`${isoDate}T00:00:00Z`).toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
    timeZone: "UTC",
  })
}

// monthlyCutoffNotice reports when Renewals paid and Canceled/Churn have
// different known_through dates (e.g. Renewals through Dec 12 vs Churn through
// Dec 10) so the in-progress MTD row flags the mixed cutoff explicitly.
export function monthlyCutoffNotice(
  renewals: MetricsResult | undefined,
  churn: MetricsResult | undefined,
  cancellations?: MetricsResult | undefined,
  timeZone = "UTC"
): MonthlyCutoffNotice | null {
  const renewalsDay = resultKnownDay(renewals, timeZone)
  const churnDay =
    resultKnownDay(churn, timeZone) ??
    resultKnownDay(cancellations, timeZone)
  if (!renewalsDay || !churnDay || renewalsDay === churnDay) return null
  return {
    renewalsThrough: renewalsDay,
    churnThrough: churnDay,
    label: `Renewals through ${formatShortDay(renewalsDay)} · canceled & churn through ${formatShortDay(churnDay)}`,
  }
}

export const dailyCsv = (rows: DailyRow[]) => ({
  header: ["date", "gained_subscribers", "churned_subscribers", "net_change"],
  rows: rows.map((r) => [
    r.date,
    r.started ?? "",
    r.canceled ?? "",
    r.net ?? "",
  ]),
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

export interface RevenueTotalRow {
  currency: string
  net: string
  deferred_revenue_opening: string
  deferred_revenue_closing: string
  credit_closing: string
  credits_sold: string
  usage_owed_opening: string
  usage_owed_closing: string
}

// revenueTotals sums revenueRows per currency using exact decimal arithmetic.
export function revenueTotals(rows: RevenueRow[]): RevenueTotalRow[] {
  const byCurrency = new Map<string, RevenueTotalRow>()
  const sum = (cur: string, a: string, b: string | undefined) => {
    const next = addDecimals(a, b ?? "0")
    if (next === null)
      throw new Error(`${cur} amount ${b ?? "0"} cannot be summed exactly`)
    return next
  }
  for (const r of rows) {
    let t = byCurrency.get(r.currency)
    if (!t) {
      t = {
        currency: r.currency,
        net: "0",
        deferred_revenue_opening: "0",
        deferred_revenue_closing: "0",
        credit_closing: "0",
        credits_sold: "0",
        usage_owed_opening: "0",
        usage_owed_closing: "0",
      }
      byCurrency.set(r.currency, t)
    }
    t.net = sum(r.currency, t.net, r.net)
    t.deferred_revenue_opening = sum(
      r.currency,
      t.deferred_revenue_opening,
      r.figures.deferred_revenue_opening
    )
    t.deferred_revenue_closing = sum(
      r.currency,
      t.deferred_revenue_closing,
      r.figures.deferred_revenue_closing
    )
    t.credit_closing = sum(
      r.currency,
      t.credit_closing,
      r.figures.credit_closing
    )
    t.credits_sold = sum(r.currency, t.credits_sold, r.figures.credits_sold)
    t.usage_owed_opening = sum(
      r.currency,
      t.usage_owed_opening,
      r.figures.usage_owed_opening
    )
    t.usage_owed_closing = sum(
      r.currency,
      t.usage_owed_closing,
      r.figures.usage_owed_closing
    )
  }
  return [...byCurrency.values()]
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

// revenueProductName resolves a revenue row's product_id to its display name
// from the catalog or metrics page product list, falling back to its key/id.
export function revenueProductName(
  productId: string | null,
  catalogProducts?: {
    id: string
    key?: string
    display_name?: string
    name?: string
  }[],
  offeredProducts?: MetricsPageProduct[]
): string {
  if (!productId) return "—"
  const catalog = catalogProducts?.find((p) => p.id === productId)
  if (catalog) return catalog.display_name || catalog.name || catalog.key || productId
  const offered = offeredProducts?.find(
    (p) =>
      p.id === productId ||
      (p.product_ids.length === 1 && p.product_ids[0] === productId)
  )
  return offered?.name || productId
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
