import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
// Dashboard › Reports: three URL-synced tabs (?tab=revenue | subscribers |
// explore) for the accountant revenue close, monthly renewals & daily
// subscribers, and the ad-hoc business measure explorer.
import { HugeiconsIcon } from "@hugeicons/react"
import { Download01Icon, PlusSignIcon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Navigate, useSearchParams } from "#orba/router"
import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query"
import { toast } from "sonner"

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
import { useAccess, useDashboardLayout } from "#orba/lib/capabilities"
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
  type Widget,
  type WidgetViz,
} from "#orba/lib/api/metrics"

import { DataCompletenessBanner } from "./data-completeness-banner"
import {
  partialBoundNote,
  partialExcludedPSPs,
  pspNarrowable,
} from "./lib"
import { ProductPicker } from "./product-picker"
import { awaitsProducts, productsInView } from "./products"
import { PSPPicker, type PSPChoice } from "./psp-picker"
import {
  draftOf,
  isCohortMeasure,
  QueryBuilder,
  queryOf,
  type Draft,
} from "./query-builder"
import {
  metricsRange,
  rangeDays,
  resolvedDates,
  widgetQuery,
  type CalendarRange,
  type DashboardRange,
} from "./range"
import { RangePicker } from "./range-picker"
import { measureLabel, useRegistry } from "./registry"
import { useUnits } from "./units"
import {
  useDashboardProducts,
  useDashboardPSP,
  useDashboardRange,
} from "./use-range"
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
  resultCsv,
  revenueCsv,
  revenueDecimal,
  revenueProductName,
  revenueRows,
  revenueTotals,
} from "./reports-model"
import {
  VIZ_LABELS,
  widgetCompatibilityError,
  WidgetEditor,
  type WidgetDraft,
} from "./widget-editor"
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
        <TabsContent value="explore">
          {tab === "explore" ? (
            <Explorer
              range={range}
              offeredProducts={page.data?.products}
              psp={activePsp}
            />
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
  extraAction,
  onDownload,
  canDownload,
  children,
}: {
  title: string
  badge?: React.ReactNode
  description: string
  extraAction?: React.ReactNode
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
          <div className="flex flex-wrap items-center gap-2">
            {extraAction}
            <Button
              size="sm"
              variant="outline"
              onClick={onDownload}
              disabled={!canDownload}
            >
              <HugeiconsIcon icon={Download01Icon} className="size-4" />
              Download CSV
            </Button>
          </div>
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
  psp,
}: {
  range: DashboardRange
  offeredProducts?: MetricsPageProduct[]
  psp?: string
}) {
  const { id: adminId } = useAdminUI()
  const { adminQueries, adminMutations, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const editable = useDashboardLayout()
  const registry = useRegistry()
  const [picked] = useDashboardProducts()
  const view = React.useMemo(
    () => ({ range, products: picked, offered: offeredProducts, psp }),
    [range, picked, offeredProducts, psp]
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
  const [savingWidget, setSavingWidget] = React.useState<Widget | null>(null)
  const dashboard = useQuery({
    ...adminQueries.dashboard(),
    enabled: editable && savingWidget !== null,
  })
  const { mutate: saveDashboard } = useMutation(
    adminMutations.saveDashboard(queryClient)
  )

  const handleDraftChange = (next: Draft) => {
    const nextIsCohort = next.measures.some(
      (m) => m === "cohort_retention" || m === "cohort_ltv"
    )
    if (nextIsCohort && viz !== "cohort" && viz !== "table") {
      setViz("cohort")
    } else if (!nextIsCohort && viz === "cohort") {
      setViz("bar")
      setDraft({ ...next, time: true })
      return
    }
    setDraft(next)
  }

  const baseQuery = queryOf(draft, { measures: [], range: { last: "30d" } })
  const narrowable = pspNarrowable(baseQuery, registry.dims)
  const pspIgnored = Boolean(psp) && registry.loaded && !narrowable
  const scopedQuery = widgetQuery(
    {
      id: "explore",
      title: "",
      viz,
      query: baseQuery,
      grid: { x: 0, y: 0, w: 1, h: 1 },
      fixed_range: false,
    },
    view,
    registry
  )
  const query =
    psp && narrowable && pspNarrowable(scopedQuery, registry.dims)
      ? { ...scopedQuery, filters: { ...scopedQuery.filters, psp: [psp] } }
      : scopedQuery

  const drawn: WidgetViz =
    draft.time || viz === "table"
      ? viz
      : viz === "donut" ||
          viz === "funnel" ||
          viz === "cohort" ||
          viz === "matrix"
        ? viz
        : "table"
  const compatError = widgetCompatibilityError(
    draft.measures.some(isCohortMeasure) && viz !== "table" ? viz : drawn,
    draft
  )
  const result = useQuery({
    ...adminQueries.widgetMetrics(query),
    enabled:
      registry.loaded &&
      !awaitsProducts(query.measures, view, registry) &&
      compatError === null,
  })

  const openSaveDialog = () => {
    const first = draft.measures[0] ?? "cash"
    const w = drawn === "cohort" ? 12 : 6
    const h = drawn === "cohort" ? 6 : 4
    setSavingWidget({
      id: `widget-${Date.now().toString(36)}`,
      title: measureLabel(first),
      viz: drawn,
      query: baseQuery,
      grid: { x: 0, y: 0, w, h },
      fixed_range: false,
    })
  }

  const handleSaveToDashboard = (saved: WidgetDraft) => {
    const existing = dashboard.data?.widgets ?? []
    const bottom = existing.reduce((y, w) => Math.max(y, w.grid.y + w.grid.h), 0)
    const width = saved.viz === "cohort" ? 12 : 6
    const height = saved.viz === "cohort" ? 6 : 4
    const nextWidget: Widget = {
      id: savingWidget?.id ?? `widget-${Date.now().toString(36)}`,
      ...saved,
      grid: { x: 0, y: bottom, w: width, h: height },
    }
    saveDashboard([...existing, nextWidget], {
      onSuccess: () => toast.success(`Added "${saved.title}" to Dashboard`),
      onError: (err) => toastApiError(err, "Save to dashboard"),
    })
  }

  return (
    <ReportCard
      title="Explore"
      badge={
        pspIgnored ? (
          <span
            data-psp-unfiltered="true"
            title="This measure covers all PSPs and cannot be filtered by provider."
            className="rounded border px-1.5 py-0.5 text-[0.6875rem] font-normal text-muted-foreground"
          >
            All PSPs
          </span>
        ) : null
      }
      description="Chart any measure, split by its dimensions, over the range picked."
      extraAction={
        editable ? (
          <Button
            size="sm"
            variant="outline"
            onClick={openSaveDialog}
            disabled={compatError !== null}
            data-save-to-dashboard
          >
            <HugeiconsIcon icon={PlusSignIcon} className="size-4" />
            Save to dashboard
          </Button>
        ) : null
      }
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
            onChange={handleDraftChange}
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
              onValueChange={(v) => {
                if (!v) return
                const nextViz = v as WidgetViz
                setViz(nextViz)
                if (
                  nextViz === "cohort" ||
                  nextViz === "matrix" ||
                  nextViz === "funnel" ||
                  nextViz === "donut"
                ) {
                  setDraft((d) => ({ ...d, time: false }))
                } else if (
                  (nextViz === "line" ||
                    nextViz === "area" ||
                    nextViz === "bar") &&
                  !draft.measures.some(isCohortMeasure)
                ) {
                  setDraft((d) => ({ ...d, time: true }))
                }
              }}
            >
              <SelectTrigger id={adminId("explore-viz")} className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent className="w-auto min-w-(--anchor-width)">
                {EXPLORE_VIZ.map((v) => (
                  <SelectItem key={v} value={v}>
                    {VIZ_LABELS[v]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>
        <div className={drawn === "cohort" ? "min-h-72" : "h-72"}>
          {compatError ? (
            <p
              role="alert"
              className="flex h-full items-center justify-center text-center text-sm text-destructive"
            >
              {compatError}
            </p>
          ) : result.data ? (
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
      {savingWidget ? (
        <WidgetEditor
          onOpenChange={(open) => {
            if (!open) setSavingWidget(null)
          }}
          initial={savingWidget}
          added
          view={view}
          registry={registry}
          onSave={handleSaveToDashboard}
        />
      ) : null}
    </ReportCard>
  )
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
            Excludes {excludedWho}
          </span>
        ) : null
      }
      description="Net recognized revenue and opening and closing deferred revenue per currency and product for an accounting month (credit columns appear when active). Download CSV for the full breakdown by revenue account, credits, and usage owed. Past months read the same every time."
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
          Recognized and deferred revenue exclude{" "}
          <span className="font-medium text-foreground">{excludedWho}</span>{" "}
          while its payment history {excludedVerb} syncing.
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
