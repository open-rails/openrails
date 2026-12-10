import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
// Dashboard › Reports: three URL-synced tabs (?tab=revenue | subscribers |
// explore) for the accountant revenue close, monthly renewals & daily
// subscribers, and the ad-hoc business measure explorer.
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
import {
  CHART_VIZ,
  type MetricsPageProduct,
  type MetricsResult,
  type WidgetViz,
} from "#orba/lib/api/metrics"

import { DataCompletenessBanner } from "./data-completeness-banner"
import { ProductPicker } from "./product-picker"
import { awaitsProducts, productsInView } from "./products"
import { draftOf, QueryBuilder, queryOf, type Draft } from "./query-builder"
import {
  metricsRange,
  rangeDays,
  resolvedDates,
  widgetQuery,
  type CalendarRange,
  type DashboardRange,
} from "./range"
import { RangePicker } from "./range-picker"
import { useRegistry } from "./registry"
import { useUnits } from "./units"
import { useDashboardProducts, useDashboardRange } from "./use-range"
import {
  MAX_DAYS,
  churnQuery,
  dailyCsv,
  dailyQuery,
  dailyRows,
  isCurrentMonth,
  monthlyCsv,
  monthlyRows,
  recentMonths,
  renewalsQuery,
  resultCsv,
  revenueCsv,
  revenueDecimal,
  revenueProductName,
  revenueRows,
} from "./reports-model"
import { VIZ_LABELS } from "./widget-editor"
import { WidgetVizView } from "./widget-viz"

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

const add = (a: number | null, b: number | null) =>
  a === null || b === null ? null : a + b

const percent = (ratio: number | null) =>
  ratio === null
    ? "—"
    : `${(ratio * 100).toLocaleString(undefined, { maximumFractionDigits: 2 })}%`

const suffix = (result: MetricsResult) => {
  const dates = resolvedDates(result)
  return dates ? `-${dates.from}-to-${dates.to}` : ""
}

type ReportsTab = "revenue" | "subscribers" | "explore"

function reportsTab(value: string | null): ReportsTab {
  if (value === "subscribers" || value === "explore") return value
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
  const tab = reportsTab(params.get("tab"))
  const page = useQuery({
    ...adminQueries.metricsPage({ range: metricsRange(range), currency: "" }),
    placeholderData: keepPreviousData,
  })
  const dates = page.data ? resolvedDates(page.data) : undefined
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">Reports</h1>
        {tab !== "revenue" ? <RangePicker dates={dates} /> : null}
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
            <TabsTrigger value="explore" className={LINE_TAB}>
              Explore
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
              />
              <DailyReport range={range} />
            </>
          ) : null}
        </TabsContent>
        <TabsContent value="explore">
          {tab === "explore" ? (
            <Explorer range={range} offeredProducts={page.data?.products} />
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
  description,
  onDownload,
  canDownload,
  children,
}: {
  title: string
  description: string
  onDownload: () => void
  canDownload: boolean
  children: React.ReactNode
}) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>{title}</CardTitle>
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

const EXPLORE_VIZ = CHART_VIZ.filter((v) => v !== "kpi" && v !== "stat")

// Explorer charts business measures from the registry over the page's range
// and products, split by their dimensions, with their table as CSV.
function Explorer({
  range,
  offeredProducts,
}: {
  range: DashboardRange
  offeredProducts?: MetricsPageProduct[]
}) {
  const { id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const registry = useRegistry()
  const [picked] = useDashboardProducts()
  const view = React.useMemo(
    () => ({ range, products: picked, offered: offeredProducts }),
    [range, picked, offeredProducts]
  )
  const products = React.useMemo(() => productsInView(undefined, view), [view])
  const [draft, setDraft] = React.useState<Draft>(() =>
    draftOf({
      measures: ["cash"],
      by: ["time"],
      grain: "auto",
      range: { last: "30d" },
    })
  )
  const [viz, setViz] = React.useState<WidgetViz>("bar")
  const query = widgetQuery(
    {
      id: "explore",
      title: "",
      viz,
      query: queryOf(draft, { measures: [], range: { last: "30d" } }),
      grid: { x: 0, y: 0, w: 1, h: 1 },
      fixed_range: false,
    },
    view,
    registry
  )
  const result = useQuery({
    ...adminQueries.widgetMetrics(query),
    enabled: registry.loaded && !awaitsProducts(query.measures, view, registry),
  })
  const drawn: WidgetViz =
    draft.time || viz === "table"
      ? viz
      : viz === "donut" || viz === "funnel"
        ? viz
        : "table"
  return (
    <ReportCard
      title="Explore"
      description="Chart any measure, split by its dimensions, over the range picked."
      canDownload={!!result.data?.rows.length}
      onDownload={() => {
        if (!result.data) return
        const csv = resultCsv(result.data)
        downloadCsv(
          `${draft.measures.join("-")}${suffix(result.data)}.csv`,
          csv.header,
          csv.rows
        )
      }}
    >
      <div className="flex flex-col gap-4">
        <div className="grid gap-4 lg:grid-cols-[1fr_12rem]">
          <QueryBuilder
            draft={draft}
            onChange={setDraft}
            registry={registry}
            range={metricsRange(range)}
            products={offeredProducts}
          />
          <div className="flex flex-col gap-1.5">
            <ProductPicker products={offeredProducts} />
            <label htmlFor={adminId("explore-viz")} className="text-sm">
              Chart type
            </label>
            <Select
              items={EXPLORE_VIZ.map((v) => ({
                value: v,
                label: VIZ_LABELS[v],
              }))}
              value={viz}
              onValueChange={(v) => v && setViz(v as WidgetViz)}
            >
              <SelectTrigger id={adminId("explore-viz")} className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {EXPLORE_VIZ.map((v) => (
                  <SelectItem key={v} value={v}>
                    {VIZ_LABELS[v]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>
        <div className="h-72">
          {result.data ? (
            <WidgetVizView
              viz={drawn}
              result={result.data}
              query={query}
              products={products}
              registry={registry}
            />
          ) : (
            <ReportState
              loading={result.isPending}
              error={result.error}
              retry={() => void result.refetch()}
              empty={false}
            />
          )}
        </div>
      </div>
    </ReportCard>
  )
}

function DailyReport({ range }: { range: DashboardRange }) {
  const { adminQueries } = useAdminServices()

  const tooLong = rangeDays(range) > MAX_DAYS
  const query = useQuery({
    ...adminQueries.widgetMetrics(dailyQuery(range)),
    enabled: !tooLong,
  })
  const rows = query.data ? dailyRows(query.data) : []
  const totals = rows.reduce<{
    started: number | null
    canceled: number | null
    net: number | null
  }>(
    (t, r) => ({
      started: add(t.started, r.started),
      canceled: add(t.canceled, r.canceled),
      net: add(t.net, r.net),
    }),
    { started: 0, canceled: 0, net: 0 }
  )
  return (
    <ReportCard
      title="Daily subscribers"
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
            <TableRow>
              <TableCell>Total</TableCell>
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
}: {
  range: DashboardRange
  dates?: CalendarRange
  timeZone?: string
}) {
  const { adminQueries } = useAdminServices()

  const ready = "from" in range || !!dates || !!timeZone
  const renewals = useQuery({
    ...adminQueries.widgetMetrics(renewalsQuery(range, dates, timeZone)),
    enabled: ready,
  })
  const churn = useQuery({
    ...adminQueries.widgetMetrics(churnQuery(range, dates, timeZone)),
    enabled: ready,
  })
  const rows =
    renewals.data && churn.data ? monthlyRows(renewals.data, churn.data) : []
  const error = renewals.error ?? churn.error
  const activeZone =
    renewals.data?.timezone ?? churn.data?.timezone ?? timeZone ?? "UTC"
  return (
    <ReportCard
      title="Monthly renewals"
      description="Renewals paid (at the first try or after retries) by the month they came due, cancellations and subscriber churn across full calendar months in the accounting timezone; churn is the customers who lost all recurring revenue in the month over those who had some when it began. An in-progress month shows month-to-date figures."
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
          loading={!ready || renewals.isPending || churn.isPending}
          error={error}
          retry={() => {
            void renewals.refetch()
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
                    <span className="inline-flex items-center gap-1.5">
                      <span>{utcMonth(r.month)}</span>
                      {mtd ? (
                        <span
                          className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
                          title="Month in progress; figures show month-to-date activity without annualizing churn."
                        >
                          MTD
                        </span>
                      ) : null}
                    </span>
                  </TableCell>
                  <TableCell
                    className="text-right tabular-nums"
                    data-cell="renewals"
                  >
                    {count(r.renewals)}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {count(r.canceled)}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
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
}: {
  timeZone?: string
  offeredProducts?: MetricsPageProduct[]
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
  const rows = report.data ? revenueRows(report.data) : []
  return (
    <ReportCard
      title="Monthly revenue report"
      description="An accounting month's recognised revenue by account, deferred revenue, unspent credit and usage owed as it opens and closes, and credits sold, per currency and product, for your accountant. A past month reads the same every time."
      canDownload={!!report.data}
      onDownload={() => {
        if (!report.data) return
        const csv = revenueCsv(report.data)
        downloadCsv(`revenue-${report.data.month}.csv`, csv.header, csv.rows)
      }}
    >
      <div className="mb-3 w-40">
        <Select value={month} onValueChange={(v) => v && setMonth(v)}>
          <SelectTrigger aria-label="Month">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {months.map((m) => (
              <SelectItem key={m} value={m}>
                {utcMonth(m)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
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
              <TableHead className="text-right">Unspent credit</TableHead>
              <TableHead className="text-right">Credits sold</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => {
              const productLabel = revenueProductName(
                r.product,
                catalogProducts.data?.data,
                offeredProducts
              )
              const hasScale = currencyScale(r.currency) !== undefined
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
                  {[
                    r.net,
                    r.figures.deferred_revenue_opening,
                    r.figures.deferred_revenue_closing,
                    r.figures.credit_closing,
                    r.figures.credits_sold,
                  ].map((v, i) => {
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
        </Table>
      )}
    </ReportCard>
  )
}
