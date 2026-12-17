import { useAdminServices } from "#orba/context"
// Dashboard › Reports: two URL-synced tabs (?tab=revenue | subscribers) for
// the accountant revenue close and monthly renewals & daily subscribers.
import { HugeiconsIcon } from "@hugeicons/react"
import { Download01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Navigate, useSearchParams } from "#orba/router"
import { keepPreviousData, useQuery } from "@tanstack/react-query"

import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableFooter,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "#orba/components/ui/tabs"
import { ApiError } from "#orba/lib/api/client"
import { useAccess } from "#orba/lib/capabilities"
import { downloadCsv } from "#orba/lib/csv"
import { currencyScale, formatSummaryAmount } from "#orba/lib/format"

import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import type { MetricsPageProduct, MetricsResult } from "#orba/lib/api/metrics"

import { DataCompletenessBanner } from "./data-completeness-banner"
import {
  partialBoundLabel,
  partialBoundNote,
  partialExcludedPSPs,
} from "./lib"
import { PSPPicker, type PSPChoice } from "./psp-picker"
import {
  metricsRange,
  rangeDays,
  resolvedDates,
  type CalendarRange,
  type DashboardRange,
} from "./range"
import { RangePicker } from "./range-picker"
import { useUnits } from "./units"
import { useDashboardPSP, useDashboardRange } from "./use-range"
import {
  MAX_DAYS,
  cancellationsQuery,
  churnQuery,
  dailyCsv,
  dailyQuery,
  dailyRows,
  dailyTotals,
  isCurrentMonth,
  monthlyCsv,
  monthlyCutoffNotice,
  monthlyRows,
  recentMonths,
  renewalsQuery,
  revenueCsv,
  revenueDecimal,
  revenueProductName,
  revenueRows,
  revenueTotals,
} from "./reports-model"

const utcDay = (date: string) =>
  new Date(`${date}T00:00:00Z`).toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
    year: "numeric",
    timeZone: "UTC",
  })

const utcMonth = (month: string) =>
  new Date(`${month}-01T00:00:00Z`).toLocaleDateString(undefined, {
    month: "short",
    year: "numeric",
    timeZone: "UTC",
  })

const count = (n: number | null) => n?.toLocaleString() ?? "—"

const signed = (n: number | null) =>
  n !== null && n > 0 ? `+${count(n)}` : count(n)

const percent = (ratio: number | null) =>
  ratio === null
    ? "—"
    : `${(ratio * 100).toLocaleString(undefined, { maximumFractionDigits: 2 })}%`

const suffix = (result: MetricsResult) => {
  const dates = resolvedDates(result)
  return dates ? `-${dates.from}-to-${dates.to}` : ""
}

type ReportsTab = "revenue" | "subscribers"

function reportsTab(value: string | null): ReportsTab {
  if (value === "subscribers") return value
  return "revenue"
}

const LINE_TAB =
  "h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"

export function ReportsPage() {
  const access = useAccess()
  const [range] = useDashboardRange()
  if (!access) return null
  if (!access.metrics) return <Navigate to="/" replace />
  return <Reports range={range} />
}

function Reports({ range }: { range: DashboardRange }) {
  const { adminQueries } = useAdminServices()
  const [params, setParams] = useSearchParams()
  const [psp] = useDashboardPSP()
  const tab = reportsTab(params.get("tab"))
  const page = useQuery({
    ...adminQueries.metricsPage({ range: metricsRange(range), currency: "" }),
    placeholderData: keepPreviousData,
  })
  const dates = page.data ? resolvedDates(page.data) : undefined
  const pspList = JSON.stringify(
    (page.data?.freshness ?? []).map(({ psp_id, key }) => ({ psp_id, key }))
  )
  const psps = React.useMemo<PSPChoice[]>(
    () => JSON.parse(pspList) as PSPChoice[],
    [pspList]
  )
  const activePsp = psp && psps.some((p) => p.psp_id === psp) ? psp : undefined
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">Reports</h1>
        {tab !== "revenue" ? (
          <div className="flex flex-wrap items-center gap-2">
            <PSPPicker psps={psps} />
            <RangePicker dates={dates} />
          </div>
        ) : null}
      </div>
      <DataCompletenessBanner />
      <Tabs
        value={tab}
        onValueChange={(next) => {
          const updated = new URLSearchParams(params)
          if (!next || next === "revenue") updated.delete("tab")
          else updated.set("tab", next)
          setParams(updated)
        }}
        className="flex flex-col gap-4"
      >
        <div className="overflow-x-auto">
          <TabsList
            variant="line"
            className="w-max min-w-full justify-start gap-6 rounded-none p-0"
          >
            <TabsTrigger value="revenue" className={LINE_TAB}>
              Revenue
            </TabsTrigger>
            <TabsTrigger value="subscribers" className={LINE_TAB}>
              Subscribers & renewals
            </TabsTrigger>
          </TabsList>
        </div>
        <TabsContent value="revenue">
          {tab === "revenue" ? (
            <RevenueReportCard
              timeZone={
                page.data?.timezone ?? (page.isError ? "UTC" : undefined)
              }
              offeredProducts={page.data?.products}
              freshness={page.data?.freshness}
            />
          ) : null}
        </TabsContent>
        <TabsContent value="subscribers" className="flex flex-col gap-4">
          {tab === "subscribers" ? (
            <>
              <MonthlyReport
                range={range}
                dates={dates}
                timeZone={
                  page.data?.timezone ?? (page.isError ? "UTC" : undefined)
                }
                psp={activePsp}
              />
              <DailyReport range={range} psp={activePsp} />
            </>
          ) : null}
        </TabsContent>
      </Tabs>
    </div>
  )
}

function failure(error: unknown) {
  if (error instanceof ApiError && error.isPermissionDenied)
    return "Your role cannot read metrics."
  return error instanceof Error ? error.message : "The report failed to load."
}

function ReportCard({
  title,
  badge,
  description,
  onDownload,
  canDownload,
  children,
}: {
  title: string
  badge?: React.ReactNode
  description: string
  onDownload: () => void
  canDownload: boolean
  children: React.ReactNode
}) {
  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex flex-wrap items-center gap-2">
          <span>{title}</span>
          {badge}
        </CardTitle>
        <CardDescription>{description}</CardDescription>
        <CardAction>
          <Button
            size="sm"
            variant="outline"
            onClick={onDownload}
            disabled={!canDownload}
          >
            <HugeiconsIcon icon={Download01Icon} className="size-4" />
            Download CSV
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent className="overflow-x-auto">{children}</CardContent>
    </Card>
  )
}

function ReportState({
  loading,
  error,
  retry,
  empty,
}: {
  loading: boolean
  error: unknown
  retry: () => void
  empty: boolean
}) {
  if (loading)
    return (
      <div className="grid gap-2" aria-busy>
        {Array.from({ length: 5 }).map((_, i) => (
          <Skeleton key={i} className="h-6 w-full" />
        ))}
      </div>
    )
  if (error)
    return (
      <div
        role="alert"
        className="flex flex-wrap items-center gap-3 text-sm text-destructive"
      >
        {failure(error)}
        <Button size="sm" variant="outline" onClick={retry}>
          Retry
        </Button>
      </div>
    )
  if (empty)
    return (
      <p className="py-6 text-center text-sm text-muted-foreground">
        Nothing in this range. Pick a wider range.
      </p>
    )
  return null
}

function DailyReport({
  range,
  psp,
}: {
  range: DashboardRange
  psp?: string
}) {
  const { adminQueries } = useAdminServices()

  const tooLong = rangeDays(range) > MAX_DAYS
  const query = useQuery({
    ...adminQueries.widgetMetrics(dailyQuery(range)),
    enabled: !tooLong,
  })
  const rows = query.data ? dailyRows(query.data) : []
  const totals = dailyTotals(rows)
  return (
    <ReportCard
      title="Daily subscribers"
      badge={
        psp ? (
          <span
            data-psp-unfiltered="true"
            title="Daily subscriber movements are tracked across all PSPs."
            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
          >
            All PSPs
          </span>
        ) : null
      }
      description="Customers who gained recurring revenue (new or back) and who lost all of it each day in the accounting timezone, newest first."
      canDownload={rows.length > 0}
      onDownload={() => {
        if (!query.data) return
        const csv = dailyCsv(rows)
        downloadCsv(
          `daily-subscribers${suffix(query.data)}.csv`,
          csv.header,
          csv.rows
        )
      }}
    >
      {tooLong ? (
        <p className="py-6 text-center text-sm text-muted-foreground">
          The daily report covers at most {MAX_DAYS} days. Pick a shorter range.
        </p>
      ) : rows.length === 0 || query.error ? (
        <ReportState
          loading={query.isPending}
          error={query.error}
          retry={() => void query.refetch()}
          empty={rows.length === 0}
        />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Date</TableHead>
              <TableHead className="text-right">Gained</TableHead>
              <TableHead className="text-right">Lost</TableHead>
              <TableHead className="text-right">Net change</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {[...rows].reverse().map((r) => (
              <TableRow key={r.date}>
                <TableCell className="tabular-nums">{utcDay(r.date)}</TableCell>
                <TableCell className="text-right tabular-nums">
                  {count(r.started)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {count(r.canceled)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {signed(r.net)}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
          <TableFooter>
            <TableRow data-daily-total>
              <TableCell>
                <span className="inline-flex items-center gap-1.5">
                  <span>Total</span>
                  {totals.partial ? (
                    <span
                      data-partial-total="true"
                      className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
                      title={`Partial total: excludes ${totals.missingDays} ${totals.missingDays === 1 ? "day" : "days"} awaiting provider data.`}
                    >
                      partial
                    </span>
                  ) : null}
                </span>
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {count(totals.started)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {count(totals.canceled)}
              </TableCell>
              <TableCell className="text-right tabular-nums">
                {signed(totals.net)}
              </TableCell>
            </TableRow>
          </TableFooter>
        </Table>
      )}
    </ReportCard>
  )
}

function MonthlyReport({
  range,
  dates,
  timeZone,
  psp,
}: {
  range: DashboardRange
  dates?: CalendarRange
  timeZone?: string
  psp?: string
}) {
  const { adminQueries } = useAdminServices()

  const ready = "from" in range || !!dates || !!timeZone
  const renewals = useQuery({
    ...adminQueries.widgetMetrics(renewalsQuery(range, dates, timeZone, psp)),
    enabled: ready,
  })
  const cancellations = useQuery({
    ...adminQueries.widgetMetrics(
      cancellationsQuery(range, dates, timeZone, psp)
    ),
    enabled: ready,
  })
  const churn = useQuery({
    ...adminQueries.widgetMetrics(churnQuery(range, dates, timeZone, psp)),
    enabled: ready,
  })
  const hasCancellations =
    Boolean(cancellations.data) ||
    Boolean(churn.data?.columns.some((c) => c.name === "cancellations"))
  const rows =
    renewals.data && churn.data && hasCancellations
      ? monthlyRows(renewals.data, churn.data, cancellations.data)
      : []
  const error = renewals.error ?? cancellations.error ?? churn.error
  const activeZone =
    renewals.data?.timezone ??
    churn.data?.timezone ??
    cancellations.data?.timezone ??
    timeZone ??
    "UTC"
  const cutoffNotice = monthlyCutoffNotice(
    renewals.data,
    churn.data,
    cancellations.data,
    activeZone
  )
  const partialRenewals = partialExcludedPSPs(renewals.data, psp)
  const partialChurn = partialExcludedPSPs(churn.data, psp)
  const partialExcluded =
    partialRenewals.length > 0 ? partialRenewals : partialChurn
  const partialWho = partialExcluded.join(", ")
  const partialVerb = partialExcluded.length === 1 ? "finishes" : "finish"
  const partialBadgeLabel =
    partialRenewals.length > 0 && partialChurn.length > 0
      ? `Renewals exclude ${partialWho} · churn partial`
      : partialRenewals.length > 0
        ? `Renewals exclude ${partialWho}`
        : `Partial · ${partialWho} syncing`
  const partialBadgeTitle =
    partialRenewals.length > 0 && partialChurn.length > 0
      ? `Renewals paid excludes ${partialWho} and churn rate is partial while ${partialWho} ${partialVerb} syncing; canceled counts include all PSPs.`
      : partialRenewals.length > 0
        ? partialBoundNote(partialRenewals, "lower_bound")
        : partialBoundNote(partialChurn, "partial_syncing", "ratio")
  return (
    <ReportCard
      title="Monthly renewals"
      badge={
        partialExcluded.length > 0 ? (
          <span
            data-partial-bound="partial"
            title={partialBadgeTitle}
            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
          >
            {partialBadgeLabel}
          </span>
        ) : null
      }
      description="Renewals paid (at the first try or after retries) by the month they came due, non-reversed cancellations (excluding plan upgrades), and subscriber churn across full calendar months in the accounting timezone; churn is the customers who lost all recurring revenue in the month over those who had some when it began. An in-progress month shows month-to-date figures."
      canDownload={rows.length > 0}
      onDownload={() => {
        if (!renewals.data) return
        const csv = monthlyCsv(rows)
        downloadCsv(
          `monthly-renewals${suffix(renewals.data)}.csv`,
          csv.header,
          csv.rows
        )
      }}
    >
      {rows.length === 0 || error ? (
        <ReportState
          loading={
            !ready ||
            renewals.isPending ||
            cancellations.isPending ||
            churn.isPending
          }
          error={error}
          retry={() => {
            void renewals.refetch()
            void cancellations.refetch()
            void churn.refetch()
          }}
          empty={rows.length === 0}
        />
      ) : (
        <Table data-report="monthly-renewals">
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Month</TableHead>
              <TableHead className="text-right">Renewals paid</TableHead>
              <TableHead className="text-right">Canceled</TableHead>
              <TableHead className="text-right">Churn</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {[...rows].reverse().map((r) => {
              const mtd = isCurrentMonth(r.month, activeZone)
              return (
                <TableRow
                  key={r.month}
                  data-month={r.month}
                  data-mtd={mtd ? "true" : undefined}
                >
                  <TableCell>
                    <div className="flex flex-col gap-0.5">
                      <span className="inline-flex items-center gap-1.5">
                        <span>{utcMonth(r.month)}</span>
                        {mtd ? (
                          <span
                            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
                            title={
                              cutoffNotice
                                ? `Month in progress (${cutoffNotice.label}); figures show month-to-date activity without annualizing churn.`
                                : "Month in progress; figures show month-to-date activity without annualizing churn."
                            }
                          >
                            MTD
                          </span>
                        ) : null}
                      </span>
                      {mtd && cutoffNotice ? (
                        <span
                          data-mixed-cutoff="true"
                          className="text-[0.6875rem] text-muted-foreground"
                        >
                          {cutoffNotice.label}
                        </span>
                      ) : null}
                    </div>
                  </TableCell>
                  <TableCell
                    className="text-right tabular-nums"
                    data-cell="renewals"
                    title={
                      partialRenewals.length > 0 && r.renewals !== null
                        ? partialBoundNote(partialRenewals, "lower_bound")
                        : undefined
                    }
                  >
                    {partialRenewals.length > 0 && r.renewals !== null
                      ? `≥ ${count(r.renewals)}`
                      : count(r.renewals)}
                  </TableCell>
                  <TableCell
                    className="text-right tabular-nums"
                    data-cell="canceled"
                  >
                    {count(r.canceled)}
                  </TableCell>
                  <TableCell
                    className="text-right tabular-nums"
                    data-cell="churn"
                    title={
                      partialChurn.length > 0 && r.churn !== null
                        ? partialBoundNote(partialChurn, "partial_syncing", "ratio")
                        : undefined
                    }
                  >
                    {percent(r.churn)}
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      )}
    </ReportCard>
  )
}

// RevenueReportCard is an accounting month's revenue figures for the
// merchant's accountant: recognised revenue by account, deferred revenue,
// unspent credit and usage owed as the month opens and closes, and credits
// sold, per currency and product, downloaded as CSV.
// Its months are the accounting zone's, which the page's renewals read
// names; it waits for the first and keeps it while a new range reloads.
function RevenueReportCard({
  timeZone,
  offeredProducts,
  freshness,
}: {
  timeZone?: string
  offeredProducts?: MetricsPageProduct[]
  freshness?: MetricsResult["freshness"]
}) {
  const { adminQueries } = useAdminServices()
  const access = useAccess()
  const units = useUnits()
  const canReadCatalog =
    access?.catalog === "read" || access?.catalog === "update"
  const catalogProducts = useQuery({
    ...adminQueries.allProducts(),
    enabled: canReadCatalog,
  })
  const [zone, setZone] = React.useState(timeZone)
  if (timeZone && timeZone !== zone) setZone(timeZone)
  const months = React.useMemo(
    () => (zone ? recentMonths(13, zone) : []),
    [zone]
  )
  const [picked, setMonth] = React.useState<string>()
  const month = picked ?? months[1] ?? ""
  const report = useQuery({
    ...adminQueries.revenueReport(month),
    placeholderData: keepPreviousData,
    enabled: !!month,
  })
  const rows = React.useMemo(
    () => (report.data ? revenueRows(report.data) : []),
    [report.data]
  )
  const totals = React.useMemo(() => revenueTotals(rows), [rows])
  const monthItems = React.useMemo(
    () => months.map((m) => ({ value: m, label: utcMonth(m) })),
    [months]
  )
  const isMtd = Boolean(month && zone && isCurrentMonth(month, zone))
  const showUnspentCredit = rows.some(
    (r) => Number(r.figures.credit_closing ?? 0) !== 0
  )
  const showCreditsSold = rows.some(
    (r) => Number(r.figures.credits_sold ?? 0) !== 0
  )
  const showUsageOwed = rows.some(
    (r) =>
      Number(r.figures.usage_owed_opening ?? 0) !== 0 ||
      Number(r.figures.usage_owed_closing ?? 0) !== 0
  )
  const excludedPSPs = partialExcludedPSPs(
    freshness ? ({ freshness } as MetricsResult) : undefined
  )
  const excludedWho = excludedPSPs.join(", ")
  const excludedVerb = excludedPSPs.length === 1 ? "finishes" : "finish"
  return (
    <ReportCard
      title="Monthly revenue report"
      badge={
        excludedPSPs.length > 0 ? (
          <span
            data-partial-bound="lower_bound"
            title={partialBoundNote(excludedPSPs, "lower_bound")}
            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
          >
            {partialBoundLabel(excludedPSPs, "lower_bound")}
          </span>
        ) : null
      }
      description="Monthly figures by currency and product, including net revenue, deferred revenue, and any credits or usage owed. Download CSV for the full breakdown."
      canDownload={!!report.data}
      onDownload={() => {
        if (!report.data) return
        const csv = revenueCsv(report.data)
        downloadCsv(`revenue-${report.data.month}.csv`, csv.header, csv.rows)
      }}
    >
      {excludedPSPs.length > 0 ? (
        <p
          role="status"
          data-testid="revenue-completeness-warning"
          className="mb-3 rounded-md border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground"
        >
          Recognized and deferred revenue are partial while{" "}
          <span className="font-medium text-foreground">{excludedWho}</span>{" "}
          {excludedVerb} syncing.
        </p>
      ) : null}
      <div className="mb-3 flex flex-wrap items-center gap-2">
        <div className="w-40">
          <Select
            items={monthItems}
            value={month}
            onValueChange={(v) => v && setMonth(v)}
          >
            <SelectTrigger aria-label="Month">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {monthItems.map((m) => (
                <SelectItem key={m.value} value={m.value}>
                  {m.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        {isMtd ? (
          <span
            data-revenue-mtd="true"
            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
            title="Month in progress; revenue recognition posts at period end."
          >
            MTD · recognition posts at period end
          </span>
        ) : null}
      </div>
      {rows.length === 0 || report.error ? (
        <ReportState
          loading={report.isPending}
          error={report.error}
          retry={() => void report.refetch()}
          empty={rows.length === 0}
        />
      ) : (
        <Table data-report="revenue">
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>Currency</TableHead>
              <TableHead>Product</TableHead>
              <TableHead className="text-right">Net revenue</TableHead>
              <TableHead className="text-right">
                Opening deferred revenue
              </TableHead>
              <TableHead className="text-right">
                Closing deferred revenue
              </TableHead>
              {showUnspentCredit ? (
                <TableHead className="text-right">Unspent credit</TableHead>
              ) : null}
              {showCreditsSold ? (
                <TableHead className="text-right">Credits sold</TableHead>
              ) : null}
              {showUsageOwed ? (
                <>
                  <TableHead className="text-right">Opening usage owed</TableHead>
                  <TableHead className="text-right">Closing usage owed</TableHead>
                </>
              ) : null}
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => {
              const productLabel = r.product
                ? revenueProductName(
                    r.product,
                    catalogProducts.data?.data,
                    offeredProducts
                  )
                : "One-time / unattributed"
              const hasScale = currencyScale(r.currency) !== undefined
              const cells = [
                r.net,
                r.figures.deferred_revenue_opening,
                r.figures.deferred_revenue_closing,
                ...(showUnspentCredit ? [r.figures.credit_closing] : []),
                ...(showCreditsSold ? [r.figures.credits_sold] : []),
                ...(showUsageOwed
                  ? [r.figures.usage_owed_opening, r.figures.usage_owed_closing]
                  : []),
              ]
              return (
                <TableRow key={`${r.currency}|${r.product ?? ""}`}>
                  <TableCell>{r.currency}</TableCell>
                  <TableCell
                    className={
                      r.product ? undefined : "text-muted-foreground"
                    }
                    title={r.product ?? undefined}
                  >
                    {productLabel}
                  </TableCell>
                  {cells.map((v, i) => {
                    const raw = v ?? "0"
                    return (
                      <TableCell
                        key={i}
                        className="text-right tabular-nums"
                        title={
                          hasScale ? revenueDecimal(raw, r.currency) : undefined
                        }
                      >
                        {formatSummaryAmount(raw, r.currency, units)}
                      </TableCell>
                    )
                  })}
                </TableRow>
              )
            })}
          </TableBody>
          <TableFooter>
            {totals.map((t) => {
              const hasScale = currencyScale(t.currency) !== undefined
              const cells = [
                t.net,
                t.deferred_revenue_opening,
                t.deferred_revenue_closing,
                ...(showUnspentCredit ? [t.credit_closing] : []),
                ...(showCreditsSold ? [t.credits_sold] : []),
                ...(showUsageOwed
                  ? [t.usage_owed_opening, t.usage_owed_closing]
                  : []),
              ]
              return (
                <TableRow key={`total-${t.currency}`} data-revenue-total={t.currency}>
                  <TableCell>{t.currency}</TableCell>
                  <TableCell>Total</TableCell>
                  {cells.map((raw, i) => (
                    <TableCell
                      key={i}
                      className="text-right tabular-nums"
                      title={
                        hasScale ? revenueDecimal(raw, t.currency) : undefined
                      }
                    >
                      {formatSummaryAmount(raw, t.currency, units)}
                    </TableCell>
                  ))}
                </TableRow>
              )
            })}
          </TableFooter>
        </Table>
      )}
    </ReportCard>
  )
}
