import { useAdminServices } from "#orba/context"
// One dashboard tile: runs its saved query (POST /v1/metrics/query) under
// the page's view, renders the viz, and offers edit / delete. A kpi
// also runs its sparkline; a heading is a section title. Count widgets
// deep-link to the matching admin list.
import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  ArrowUpRight01Icon,
  Delete02Icon,
  DragDropVerticalIcon,
  InformationCircleIcon,
  MoreVerticalIcon,
  PencilIcon,
} from "@hugeicons/core-free-icons"
import { Link } from "#orba/router"
import { useQuery } from "@tanstack/react-query"
import { Button } from "#orba/components/ui/button"
import { Card, CardContent } from "#orba/components/ui/card"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "#orba/components/ui/dropdown-menu"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "#orba/components/ui/popover"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { ApiError } from "#orba/lib/api/client"
import { useMerchantConfig } from "#orba/lib/capabilities"
import { errorText } from "#orba/lib/error-text"
import {
  type MetricsPage,
  type MetricsResult,
  type QueryMetricsParams,
  type Widget,
} from "#orba/lib/api/metrics"

import { cn } from "#orba/lib/utils"

import {
  GROUP_DIM,
  churnSplitQuery,
  deepLinkFor,
  donutSlices,
  filteredCurrency,
  formatMeasure,
  formatNewSalesSplit,
  indexColumns,
  newSalesSplit,
  newSalesSplitQuery,
  otherChurn,
  pspNarrowable,
} from "./lib"
import {
  awaitsProducts,
  productName,
  productNarrowed,
  productsInView,
  type ShownProduct,
} from "./products"
import { ProgramsView } from "./programs"
import {
  DEFAULT_FORECAST_COMPARE,
  DEFAULT_FORECAST_HORIZON,
  chartDropsPsp,
  chartQuery,
  oneSeries,
  collectedQuery,
  forecastComparisonWhen,
  inCurrency,
  isForecastWidget,
  rangeLabel,
  rangeWords,
  resolvedDates,
  sparkQuery,
  widgetQuery,
  type DashboardView,
  type RangeWords,
} from "./range"
import { productNotes, tileInfo, type TileInfo } from "./info"
import type { Registry } from "./registry"
import {
  applyTileToggle,
  readTileUnitMode,
  tileToggleSpec,
  writeTileUnitMode,
  type TileUnitMode,
} from "./tile-toggle"
import { cohortSizesQuery } from "./viz/cohort"
import { WidgetVizView } from "./widget-viz"

interface TileProps {
  widget: Widget
  view: DashboardView
  registry: Registry
  // psp is the toolbar PSP filter (?psp=<id>), applied to narrowable widgets.
  psp?: string
  // empty: the merchant has no activity yet; tiles read "—" and run nothing.
  empty?: boolean
  // page is what the dashboard's reads are batched under: the server applies
  // its currency and narrows to its products, so a widget reads once,
  // before the page settles them.
  page?: MetricsPage
  // editable shows the drag handle and the edit and remove menu.
  editable?: boolean
  // onEmptyMatrix reports whether a matrix widget loaded zero rows so the
  // dashboard can collapse it into a compact 1-line bar.
  onEmptyMatrix?: (id: string, empty: boolean) => void
  // onSingleSliceDonut reports whether a donut widget loaded <= 1 non-zero
  // slice so single-product default dashboards can hide redundant 1-slice pies.
  onSingleSliceDonut?: (id: string, single: boolean) => void
  onEdit: () => void
  onDelete: () => void
}

// displayWidgetTitle drops the redundant " · <Product>" suffix on the default
// Members KPI tile when the merchant only has a single product.
export function displayWidgetTitle(
  widget: Pick<Widget, "id" | "title">,
  offered?: { id: string }[]
): string {
  if (
    widget.id.startsWith("kpi-members:") &&
    offered !== undefined &&
    offered.length <= 1 &&
    widget.title.startsWith("Members · ")
  ) {
    return "Members"
  }
  return widget.title
}

export function WidgetTile(props: TileProps) {
  if (props.widget.viz === "heading") return <HeadingTile {...props} />
  if (props.widget.viz === "programs") return <ProgramsTile {...props} />
  return <QueryTile {...props} />
}

// ProgramsTile is the dispute program standings for the month the page's
// range ends in.
function ProgramsTile({
  widget,
  view,
  psp: toolbarPSP,
  empty = false,
  editable = true,
  onEdit,
  onDelete,
}: TileProps) {
  const dates = "from" in view.range ? view.range : view.dates
  const psp = toolbarPSP ?? view.psp
  return (
    <Card
      className="group/tile @container/tile relative h-full gap-2"
      data-widget={widget.id}
    >
      <CardContent className="flex min-h-0 flex-1 flex-col gap-2">
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <span
              className="line-clamp-2 text-sm font-medium"
              title={widget.title}
            >
              {widget.title}
              {empty ? null : (
                <Popover>
                  <PopoverTrigger
                    openOnHover
                    delay={150}
                    aria-label={`About ${widget.title}`}
                    className="ml-1 inline-flex size-4 shrink-0 items-center justify-center rounded-full align-text-bottom text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
                    data-tile-info
                  >
                    <HugeiconsIcon
                      icon={InformationCircleIcon}
                      className="size-3.5"
                    />
                  </PopoverTrigger>
                  <PopoverContent data-tile-info-content>
                    <p>
                      Each card PSP's ratio in each monitoring program for the
                      month the range ends in, projected over the month against
                      the program's levels.
                    </p>
                  </PopoverContent>
                </Popover>
              )}
            </span>
          </div>
          <Toolbar editable={editable} onEdit={onEdit} onDelete={onDelete} />
        </div>
        <div className="min-h-0 flex-1">
          {empty ? (
            <div className="text-2xl font-semibold tabular-nums">—</div>
          ) : dates ? (
            <ProgramsView at={`${dates.to}T00:00:00Z`} pspId={psp} />
          ) : (
            <Skeleton className="h-6 w-2/3" />
          )}
        </div>
      </CardContent>
    </Card>
  )
}

// CHURN_WORDS name the churn types a churn tile's row counts: a short label
// and its definition.
const CHURN_WORDS: Record<string, [string, string]> = {
  unknown: ["Unknown cause", "Customers lost with no recorded reason."],
  chargeback: ["Chargebacks", "Customers lost to a chargeback."],
}

const formatAsOfDate = (iso: string, timeZone?: string) =>
  new Date(iso).toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
    year: "numeric",
    ...(timeZone ? { timeZone } : {}),
  })

const queryErrorText = (err: unknown) =>
  err instanceof ApiError && err.isPermissionDenied
    ? "Your role can't see metrics."
    : errorText(err).text

// isTile: a widget drawn as one figure (a kpi, forecast, or stat).
export const isTile = (widget: Widget) =>
  widget.viz === "kpi" || widget.viz === "forecast" || widget.viz === "stat"

function HeadingTile({ widget, editable = true, onEdit, onDelete }: TileProps) {
  return (
    <div
      className="group/tile relative flex h-full items-end justify-between gap-2 border-b pb-1"
      data-widget={widget.id}
    >
      <h2 className="truncate text-base font-semibold tracking-tight">
        {widget.title}
      </h2>
      {editable ? (
        <Toolbar editable onEdit={onEdit} onDelete={onDelete} />
      ) : null}
    </div>
  )
}

function QueryTile({
  widget: rawWidget,
  view,
  registry,
  psp: toolbarPSP,
  empty = false,
  page,
  editable = true,
  onEmptyMatrix,
  onSingleSliceDonut,
  onEdit,
  onDelete,
}: TileProps) {
  const { adminQueries } = useAdminServices()
  const canReadConfig = useMerchantConfig()

  const toggleSpec = tileToggleSpec(rawWidget, registry)
  const [unitModeState, setUnitModeState] = React.useState<{
    id: string
    mode: TileUnitMode
  }>(() => ({ id: rawWidget.id, mode: readTileUnitMode(rawWidget.id) }))
  const unitMode: TileUnitMode =
    unitModeState.id === rawWidget.id
      ? unitModeState.mode
      : readTileUnitMode(rawWidget.id)
  const activeUnitMode: TileUnitMode = toggleSpec ? unitMode : "money"
  const setUnitMode = React.useCallback(
    (next: TileUnitMode) => {
      setUnitModeState({ id: rawWidget.id, mode: next })
      writeTileUnitMode(rawWidget.id, next)
    },
    [rawWidget.id]
  )
  const widget = React.useMemo(
    () => applyTileToggle(rawWidget, activeUnitMode),
    [rawWidget, activeUnitMode]
  )

  // Apply the toolbar PSP filter to widgets whose measures accept psp and
  // neither filter nor group by it.
  const psp = toolbarPSP ?? view.psp
  const narrowable = pspNarrowable(widget.query, registry.dims)
  const pspIgnored = Boolean(psp) && registry.loaded && !narrowable
  const shownTitle = displayWidgetTitle(widget, view.offered)
  const narrowed = (q: QueryMetricsParams) =>
    narrowable && psp && pspNarrowable(q, registry.dims)
      ? { ...q, filters: { ...q.filters, psp: [psp] } }
      : q
  // What it reads: on a page, the page applies the currency and products;
  // and what it shows: in the page's currency, once settled, its products
  // as its result is split.
  const onPage = !!page
  const read = narrowed(widgetQuery(widget, view, registry, onPage))
  const query = onPage ? inCurrency(read, view.currency, registry) : read
  const products = useShownProducts(query, view)
  // Its query is final once the schema says what it takes; off a page, once
  // it knows what a picked tier group holds.
  const ready =
    registry.loaded &&
    (onPage || !awaitsProducts(widget.query.measures, view, registry))
  // A measure read from a rollup kept per UTC date says so on its title.
  const utcDays = widget.query.measures.some(
    (m) => registry.measure(m)?.utc_days
  )
  const title = utcDays ? `${shownTitle} (Days are UTC dates.)` : shownTitle
  const {
    data,
    isPending: loading,
    error,
  } = useQuery({
    ...adminQueries.widgetMetrics(read, page),
    enabled: !empty && ready,
  })
  // A rate or a median draws each week's; a level and a flow each day's.
  const rate = widget.query.measures.some(
    (m) =>
      registry.measure(m)?.unit === "ratio" ||
      registry.measure(m)?.class === "median"
  )
  // A tile with a chart of its own draws it opened large, and in its
  // sparkline when it is one line; any other draws its figure by day.
  const chart = widget.viz === "kpi" ? widget.chart : null
  const charted = (q: QueryMetricsParams, paged: boolean) =>
    productNarrowed(
      chartQuery(
        chart!,
        q,
        registry.dims(chart!.measures),
        chart!.measures.some((m) => registry.measure(m)?.unit === "ratio")
      ),
      view,
      registry,
      paged
    )
  const drawn = (q: QueryMetricsParams, paged: boolean) =>
    chart && oneSeries(chart) ? charted(q, paged) : sparkQuery(q, rate)
  const isAtRiskTile =
    widget.viz === "kpi" &&
    (widget.query.measures[0] === "mrr_at_risk" ||
      widget.query.measures[0] === "subscribers_at_risk")
  // State-only risk reasons (card_expiring, delinquent) are point-in-time only;
  // past days read status-only history, which would draw a misleading vertical
  // cliff sparkline on the last day.
  const atRiskHasStateOnly =
    isAtRiskTile &&
    (!widget.query.filters?.risk_reason?.length ||
      widget.query.filters.risk_reason.some(
        (r) => r === "card_expiring" || r === "delinquent"
      ))
  const sparkDropsPsp = chartDropsPsp(
    read,
    chart && oneSeries(chart) ? chart : null,
    registry
  )
  const bigDropsPsp = chartDropsPsp(read, chart, registry)
  const spark = useQuery({
    ...adminQueries.widgetMetrics(drawn(read, onPage), page),
    enabled:
      !empty &&
      ready &&
      widget.viz === "kpi" &&
      !atRiskHasStateOnly &&
      !sparkDropsPsp,
  })
  const [expanded, setExpanded] = React.useState(false)
  const effectiveChart = bigDropsPsp ? null : chart
  const apart = !!effectiveChart && !oneSeries(effectiveChart)
  const needsSeparateBig = apart || sparkDropsPsp
  const bigQ = apart
    ? charted(query, onPage)
    : effectiveChart && oneSeries(effectiveChart)
      ? charted(query, onPage)
      : sparkQuery(query, rate)
  const bigRead = apart
    ? charted(read, onPage)
    : effectiveChart && oneSeries(effectiveChart)
      ? charted(read, onPage)
      : sparkQuery(read, rate)
  const big = useQuery({
    ...adminQueries.widgetMetrics(bigRead, page),
    enabled: !empty && ready && needsSeparateBig && expanded,
  })
  const isForecast = isForecastWidget(widget)
  const forecastCompare = view.forecastCompare ?? DEFAULT_FORECAST_COMPARE
  const forecastWindow =
    view.forecastRange ?? view.forecastHorizon ?? DEFAULT_FORECAST_HORIZON
  const words = isForecast
    ? rangeWords(
        view.forecastRange ?? {
          preset: view.forecastHorizon ?? DEFAULT_FORECAST_HORIZON,
        },
        forecastCompare === "year" ? "previous_year" : undefined
      )
    : rangeWords(view.range, view.compare)
  // A forecast compares with what renewals or new sales brought over the
  // selected baseline (trailing window or same calendar period last year), or
  // skips comparison when disabled ("none"), independent of the historical
  // range and comparison selectors.
  const forecast = widget.viz === "forecast" && !widget.fixed_range
  const collectedKind =
    widget.query.measures[0] === "expected_new_sales" ||
    widget.query.measures[0] === "expected_new_sales_count"
      ? "initial"
      : "renewal"
  const collectedUnit: "money" | "count" =
    widget.query.measures[0] === "expected_renewals" ||
    widget.query.measures[0] === "expected_new_sales_count"
      ? "count"
      : "money"
  const collectedQ = forecast
    ? collectedQuery(
        view,
        filteredCurrency(read),
        collectedKind,
        undefined,
        collectedUnit
      )
    : null
  const collected = useQuery({
    ...adminQueries.widgetMetrics(
      collectedQ
        ? narrowed(productNarrowed(collectedQ, view, registry, onPage))
        : read,
      page
    ),
    enabled: !empty && ready && collectedQ !== null,
  })
  const compareWhen = forecast
    ? forecastComparisonWhen(forecastWindow, forecastCompare, collectedKind)
    : undefined
  // A churn tile counts the churn of the types it and its twin leave out.
  const split = churnSplitQuery(widget.viz, read)
  const others = useQuery({
    ...adminQueries.widgetMetrics(split ?? read, page),
    enabled: !empty && ready && split !== null,
  })
  const churn = otherChurn(split ? others.data : undefined).map((c) => {
    const [label, tip] = CHURN_WORDS[c.type] ?? [
      c.type.replaceAll("_", " "),
      "",
    ]
    return {
      key: c.product === undefined ? c.type : `${c.product}:${c.type}`,
      label:
        c.product === undefined
          ? label
          : `${productName(products, c.product)}: ${label}`,
      value: formatMeasure(c.rate, "ratio"),
      tip: tip || undefined,
    }
  })
  // On the New Sales KPI tile, query brand-new vs returning counts in the same
  // batch so the card renders the "% brand new · % returning" split subtitle.
  const salesSplitQ = newSalesSplitQuery(widget.viz, read)
  const salesSplitRes = useQuery({
    ...adminQueries.widgetMetrics(salesSplitQ ?? read, page),
    enabled: !empty && ready && salesSplitQ !== null,
  })
  const salesSplit = React.useMemo(
    () => (salesSplitQ ? newSalesSplit(salesSplitRes.data) : null),
    [salesSplitQ, salesSplitRes.data]
  )
  const salesSplitSubtitle = formatNewSalesSplit(salesSplit)
  // On the At-risk MRR KPI tile, pair a compact dunning recovery summary & link
  // so operators can see revenue/subscriptions saved beside MRR at risk.
  const controls = useQuery({
    ...adminQueries.merchantControls(),
    enabled: isAtRiskTile && canReadConfig,
    meta: undefined,
  })
  const readOnly = controls.data?.writes === "readonly"
  const hasRecoveredRevenue = Boolean(registry.measure("recovered_revenue"))
  const readCurrency = filteredCurrency(read)
  const recoveryQ = React.useMemo<QueryMetricsParams | null>(() => {
    if (!isAtRiskTile || !hasRecoveredRevenue) return null
    const f: Record<string, string[]> = {}
    if (readCurrency) f.currency = [readCurrency]
    if (narrowable && psp) f.psp = [psp]
    return {
      measures: [
        "dunning_recovery_rate",
        "recovered_subscriptions",
        "recovered_revenue",
      ],
      range: read.range,
      filters: Object.keys(f).length ? f : undefined,
    }
  }, [isAtRiskTile, hasRecoveredRevenue, readCurrency, narrowable, psp, read.range])
  const recovery = useQuery({
    ...adminQueries.widgetMetrics(recoveryQ ?? read, page),
    enabled: !empty && ready && recoveryQ !== null,
  })
  // Cohort sizes read beside the tile so they batch under the same page.
  const sizesQ =
    widget.viz === "cohort" && !widget.query.measures.includes("cohort_members")
      ? cohortSizesQuery(read)
      : null
  const sizes = useQuery({
    ...adminQueries.widgetMetrics(sizesQ ?? read, page),
    enabled: !empty && ready && sizesQ !== null,
  })
  const recoverySummary = React.useMemo(() => {
    if (!isAtRiskTile) return null
    const figures: TileInfo["figures"] = []
    let label = readOnly ? "Dunning paused (read-only)" : "View dunning"
    if (recoveryQ && recovery.data) {
      const idx = indexColumns(recovery.data.columns)
      const rateIdx =
        idx.measures.find((m) => m.name === "dunning_recovery_rate")?.index ??
        -1
      const subsIdx =
        idx.measures.find((m) => m.name === "recovered_subscriptions")?.index ??
        -1
      const revIdx =
        idx.measures.find((m) => m.name === "recovered_revenue")?.index ?? -1
      const curIdx = idx.dims.find((d) => d.name === "currency")?.index ?? -1
      const preferredCur = filteredCurrency(query)
      const row =
        (curIdx >= 0 && preferredCur
          ? recovery.data.rows.find((r) => String(r[curIdx]) === preferredCur)
          : undefined) ?? recovery.data.rows[0]
      const rate = row && rateIdx >= 0 ? row[rateIdx] : null
      const subs = row && subsIdx >= 0 ? Number(row[subsIdx] ?? 0) : 0
      const rev = row && revIdx >= 0 ? row[revIdx] : null
      const currency =
        (row && curIdx >= 0 ? String(row[curIdx] ?? "") : "") || preferredCur
      if (rate !== null) {
        figures.push({
          key: "dunning_recovery_rate",
          label: "Dunning recovery rate",
          value: formatMeasure(rate, "ratio"),
        })
      }
      if (subs > 0) {
        figures.push({
          key: "recovered_subscriptions",
          label: "Subscriptions recovered",
          value: subs.toLocaleString(),
        })
      }
      if (rev !== null && Number(rev) > 0) {
        figures.push({
          key: "recovered_revenue",
          label: "Revenue saved by dunning",
          value: formatMeasure(rev, "money", currency),
        })
      }
      if (!readOnly) {
        label =
          subs > 0 || (rev !== null && Number(rev) > 0)
            ? `Saved ${formatMeasure(rev ?? 0, "money", currency)} (${subs.toLocaleString()} ${subs === 1 ? "sub" : "subs"}${rate !== null ? ` · ${formatMeasure(rate, "ratio")}` : ""})`
            : rate !== null
              ? `Dunning recovery: ${formatMeasure(rate, "ratio")}`
              : "View dunning"
      }
    } else if (!readOnly) {
      return null
    }
    return { figures, label, to: "/subscriptions/dunning" }
  }, [isAtRiskTile, readOnly, recoveryQ, recovery.data, query])
  const salesSplitFigures: TileInfo["figures"] =
    salesSplit && salesSplit.total > 0
      ? [
          {
            key: "new_sales_brand_new",
            label: "Brand new",
            value: `${salesSplit.brandNew.toLocaleString()} (${salesSplit.brandNewPct}%)`,
            tip: "First-ever subscription for the customer.",
          },
          {
            key: "new_sales_returning",
            label: "Returning",
            value: `${salesSplit.returning.toLocaleString()} (${salesSplit.returningPct}%)`,
            tip: "Returning customers who started a new subscription after a prior subscription ended.",
          },
        ]
      : []
  const extraFigures = [
    ...churn,
    ...salesSplitFigures,
    ...(recoverySummary ? recoverySummary.figures : []),
  ]
  const link = deepLinkFor(widget.query, widget.viz)
  const isEmptyMatrix =
    widget.viz === "matrix" &&
    !empty &&
    !loading &&
    !error &&
    !!data &&
    data.rows.length === 0
  React.useEffect(() => {
    if (widget.viz === "matrix") {
      onEmptyMatrix?.(widget.id, isEmptyMatrix)
    }
  }, [widget.viz, widget.id, isEmptyMatrix, onEmptyMatrix])
  const isSingleSliceDonut = React.useMemo(() => {
    if (widget.viz !== "donut" || empty || loading || error || !data)
      return false
    return donutSlices(data, filteredCurrency(query)).length <= 1
  }, [widget.viz, empty, loading, error, data, query])
  React.useEffect(() => {
    if (widget.viz === "donut") {
      onSingleSliceDonut?.(widget.id, isSingleSliceDonut)
    }
  }, [widget.viz, widget.id, isSingleSliceDonut, onSingleSliceDonut])

  if (isEmptyMatrix) {
    return (
      <Card
        className="group/tile @container/tile relative h-full justify-center py-0"
        data-widget={widget.id}
        data-empty-matrix="true"
      >
        <CardContent className="flex items-center justify-between gap-3 py-2.5">
          <div className="flex min-w-0 items-center gap-2">
            <span className="truncate text-sm font-medium" title={title}>
              {shownTitle}
            </span>
            {pspIgnored ? (
              <span
                data-psp-unfiltered="true"
                title="This metric covers all PSPs and cannot be filtered by provider."
                className="shrink-0 rounded border px-1.5 py-0.5 text-[0.625rem] font-normal text-muted-foreground"
              >
                All PSPs
              </span>
            ) : null}
            <InfoButton
              widget={widget}
              data={data}
              view={view}
              products={products}
              collected={collectedQ !== null ? collected.data : undefined}
              registry={registry}
              currency={filteredCurrency(query)}
              psp={narrowable ? psp : undefined}
              extra={extraFigures}
              asOf={data ? staleAsOf(data) : null}
            />
            <span className="truncate text-xs text-muted-foreground">
              No plan moves in this range.
            </span>
          </div>
          <Toolbar
            editable={editable}
            link={link}
            onEdit={onEdit}
            onDelete={onDelete}
          />
        </CardContent>
      </Card>
    )
  }

  return (
    <Card
      className="group/tile @container/tile relative h-full gap-2"
      data-widget={widget.id}
    >
      <CardContent className="flex min-h-0 flex-1 flex-col gap-2">
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <span
              className={cn(
                "line-clamp-2",
                isTile(widget) || widget.viz === "breakdown"
                  ? "text-xs font-medium tracking-wider text-muted-foreground uppercase"
                  : "text-sm font-medium"
              )}
              title={title}
            >
              {shownTitle}
              {pspIgnored ? (
                <span
                  data-psp-unfiltered="true"
                  title="This metric covers all PSPs and cannot be filtered by provider."
                  className="ml-1.5 inline-flex shrink-0 items-center rounded border px-1 py-0.25 align-middle text-[0.625rem] leading-tight font-normal tracking-normal text-muted-foreground normal-case"
                >
                  All PSPs
                </span>
              ) : null}
              {empty ? null : (
                <InfoButton
                  inline
                  widget={widget}
                  data={data}
                  view={view}
                  products={products}
                  collected={collectedQ !== null ? collected.data : undefined}
                  registry={registry}
                  currency={filteredCurrency(query)}
                  psp={narrowable ? psp : undefined}
                  extra={extraFigures}
                  asOf={data ? staleAsOf(data) : null}
                />
              )}
            </span>
          </div>
          <div className="flex shrink-0 items-center gap-1">
            {toggleSpec && !empty ? (
              <div
                role="group"
                aria-label={`${shownTitle} unit`}
                data-tile-unit-toggle={rawWidget.id}
                className="inline-flex shrink-0 items-center rounded-md border bg-muted/40 p-0.5 text-[11px] leading-none"
              >
                <button
                  type="button"
                  aria-pressed={activeUnitMode === "money"}
                  onClick={() => setUnitMode("money")}
                  className={cn(
                    "cursor-pointer rounded-[4px] px-1.5 py-0.5 font-medium transition-colors",
                    activeUnitMode === "money"
                      ? "bg-background text-foreground shadow-xs"
                      : "text-muted-foreground hover:text-foreground"
                  )}
                >
                  {toggleSpec.moneyLabel}
                </button>
                <button
                  type="button"
                  aria-pressed={activeUnitMode === "count"}
                  onClick={() => setUnitMode("count")}
                  className={cn(
                    "cursor-pointer rounded-[4px] px-1.5 py-0.5 font-medium transition-colors",
                    activeUnitMode === "count"
                      ? "bg-background text-foreground shadow-xs"
                      : "text-muted-foreground hover:text-foreground"
                  )}
                >
                  {toggleSpec.countLabel}
                </button>
              </div>
            ) : null}
            <Toolbar
              editable={editable}
              link={link}
              onEdit={onEdit}
              onDelete={onDelete}
            />
          </div>
        </div>
        <div className="min-h-0 flex-1">
          {empty ? (
            <div className="text-2xl font-semibold tabular-nums">—</div>
          ) : (
            <TileBody
              loading={loading && !data}
              error={error}
              widget={widget}
              data={data ?? null}
              spark={
                atRiskHasStateOnly || sparkDropsPsp ? undefined : spark.data
              }
              subtitle={salesSplitSubtitle}
              collected={collectedQ !== null ? collected.data : undefined}
              sizes={sizesQ ? { result: sizes.data } : undefined}
              compareWhen={compareWhen}
              words={words}
              registry={registry}
              query={query}
              products={products}
              onExpand={
                widget.viz === "kpi" && data
                  ? () => setExpanded(true)
                  : undefined
              }
            />
          )}
        </div>
        {!empty && recoverySummary ? (
          <Link
            to={recoverySummary.to}
            data-at-risk-recovery=""
            title={recoverySummary.label}
            className="flex min-w-0 items-center gap-1 text-[11px] text-muted-foreground tabular-nums hover:text-foreground hover:underline"
          >
            <span className="truncate">{recoverySummary.label}</span>
            <span className="shrink-0" aria-hidden="true">
              →
            </span>
          </Link>
        ) : null}
      </CardContent>
      {expanded && data ? (
        <ExpandedTile
          widget={bigDropsPsp ? { ...widget, chart: undefined } : widget}
          data={data}
          subtitle={salesSplitSubtitle}
          spark={needsSeparateBig ? big.data : spark.data}
          sparkError={needsSeparateBig ? big.error : spark.error}
          sparkQuery={bigQ}
          query={query}
          words={words}
          products={products}
          registry={registry}
          onClose={() => setExpanded(false)}
        />
      ) : null}
    </Card>
  )
}

// ExpandedTile is a tile opened large: its figure and change, then its
// measure each day (each week for a rate) over the range with axes, and a
// tooltip giving each point's date and value. A flow draws bars, a level
// or a rate a line.
function ExpandedTile({
  widget,
  data,
  subtitle,
  spark,
  sparkError,
  sparkQuery: sq,
  query,
  words,
  products,
  registry,
  onClose,
}: {
  widget: Widget
  data: MetricsResult
  subtitle?: string | null
  spark?: MetricsResult
  sparkError?: unknown
  sparkQuery: QueryMetricsParams
  query: QueryMetricsParams
  words: RangeWords
  products: ShownProduct[]
  registry: Registry
  onClose: () => void
}) {
  // Counts by day are bars (a chart of its own, or a flow's figure); a
  // level's or a rate's are lines.
  const counted = (name?: string) => {
    const c = registry.measure(name ?? "")?.class
    return c === "additive" || c === "distinct"
  }
  const flow = widget.chart
    ? widget.chart.measures.every(
        (m) => counted(m) && registry.measure(m)?.unit !== "money"
      )
    : counted(widget.query.measures[0])
  const dates = resolvedDates(data)
  const per = widget.chart
    ? widget.chart.label
    : sq.grain === "day"
      ? "each day"
      : `each ${sq.grain}`
  return (
    <Dialog open onOpenChange={(open) => (open ? null : onClose())}>
      <DialogContent className="sm:max-w-3xl" data-expanded-widget={widget.id}>
        <DialogHeader>
          <DialogTitle>{widget.title}</DialogTitle>
          <DialogDescription data-expanded-label>
            {dates ? `${rangeLabel(dates)}: ` : ""}
            {per}
          </DialogDescription>
        </DialogHeader>
        <div className="max-h-40 min-h-20 overflow-y-auto">
          <WidgetVizView
            viz="kpi"
            result={data}
            subtitle={subtitle}
            query={query}
            words={words}
            products={products}
            registry={registry}
          />
        </div>
        <div className="h-72" data-expanded-chart>
          {spark ? (
            <WidgetVizView
              viz={flow ? "bar" : "line"}
              result={spark}
              query={sq}
              label={
                widget.chart && oneSeries(widget.chart)
                  ? widget.chart.label
                  : undefined
              }
              products={products}
              registry={registry}
            />
          ) : sparkError ? (
            <div
              className="flex h-full items-center justify-center text-center text-xs text-destructive"
              role="alert"
            >
              {queryErrorText(sparkError)}
            </div>
          ) : (
            <Skeleton className="h-full w-full" />
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

// InfoButton says what a tile's number is, its window, what it assumes and
// why a value it cannot know reads "—": on hover, focus or a tap.
function InfoButton({
  widget,
  data,
  view,
  products,
  collected,
  registry,
  currency,
  psp,
  extra = [],
  asOf,
  inline = false,
}: {
  widget: Widget
  data?: MetricsResult
  view: DashboardView
  products: ShownProduct[]
  collected?: MetricsResult
  registry: Registry
  currency?: string
  psp?: string
  // extra are figures the tile reads beside its query (a churn tile's other
  // causes).
  extra?: TileInfo["figures"]
  asOf: string | null
  inline?: boolean
}) {
  const info = tileInfo(widget, data, registry, {
    currency,
    collected,
    psp,
    products,
  })
  const notes = [
    ...info.notes,
    ...productNotes(widget.query, data, view, products, registry),
  ]
  const figures = [...info.figures, ...extra]
  return (
    <Popover>
      <PopoverTrigger
        openOnHover
        delay={150}
        aria-label={`About ${widget.title}`}
        className={
          inline
            ? "ml-1 inline-flex size-4 shrink-0 items-center justify-center rounded-full align-text-bottom text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
            : "-m-1 flex size-6 shrink-0 items-center justify-center rounded-full text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
        }
        data-tile-info
      >
        <HugeiconsIcon icon={InformationCircleIcon} className="size-3.5" />
      </PopoverTrigger>
      <PopoverContent data-tile-info-content>
        <p>{info.what}</p>
        {info.window ? (
          <p className="mt-1.5 text-muted-foreground">{info.window}</p>
        ) : null}
        {figures.length > 0 ? (
          <dl className="mt-2 grid grid-cols-[1fr_auto] gap-x-3 gap-y-0.5 tabular-nums">
            {figures.map((f) => (
              <div key={f.key} className="contents" data-figure={f.key}>
                <dt className="text-muted-foreground">
                  {f.label}
                  {f.tip ? (
                    <span className="block text-[0.6875rem] opacity-80">
                      {f.tip}
                    </span>
                  ) : null}
                </dt>
                <dd className="text-right font-medium">{f.value}</dd>
              </div>
            ))}
          </dl>
        ) : null}
        {asOf ? (
          <p className="mt-1.5 text-muted-foreground">
            Its provider's record runs to {formatAsOfDate(asOf, data?.timezone)}
            {data?.columns.some((c) => c.kind === "time")
              ? ": values after that are shaded and unverified."
              : data && isProjectedMemberFigure(data)
                ? ": this count is projected forward from then after known scheduled ends."
                : ": this is the figure as of then."}
          </p>
        ) : null}
        {notes.map((note) => (
          <p key={note} className="mt-1.5">
            {note}
          </p>
        ))}
      </PopoverContent>
    </Popover>
  )
}

function Toolbar({
  editable,
  link,
  onEdit,
  onDelete,
}: {
  editable: boolean
  link?: string | null
  onEdit: () => void
  onDelete: () => void
}) {
  if (!editable && !link) return null
  return (
    <div className="-my-1 -mr-1 flex shrink-0 items-center gap-0.5 opacity-0 transition-opacity group-hover/tile:opacity-100 focus-within:opacity-100 has-aria-expanded:opacity-100">
      {editable && (
        <HugeiconsIcon
          icon={DragDropVerticalIcon}
          aria-hidden
          className="widget-drag-handle size-6 shrink-0 cursor-grab p-1.5 text-muted-foreground active:cursor-grabbing"
        />
      )}
      {link ? (
        <Link
          to={link}
          className="flex size-6 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
          title="Open matching list"
          aria-label="Open matching list"
        >
          <HugeiconsIcon icon={ArrowUpRight01Icon} className="size-3.5" />
        </Link>
      ) : null}
      {editable && (
        <DropdownMenu>
          <DropdownMenuTrigger
            render={
              <Button
                variant="ghost"
                size="icon"
                className="size-6"
                aria-label="Widget menu"
              >
                <HugeiconsIcon icon={MoreVerticalIcon} className="size-3.5" />
              </Button>
            }
          />
          <DropdownMenuContent align="end">
            <DropdownMenuItem onClick={onEdit}>
              <HugeiconsIcon icon={PencilIcon} className="size-3.5" />
              Edit widget
            </DropdownMenuItem>
            <DropdownMenuItem onClick={onDelete} variant="destructive">
              <HugeiconsIcon icon={Delete02Icon} className="size-3.5" /> Remove
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      )}
    </div>
  )
}

function TileBody({
  loading,
  error,
  widget,
  data,
  spark,
  subtitle,
  collected,
  sizes,
  compareWhen,
  words,
  registry,
  query,
  products,
  onExpand,
}: {
  loading: boolean
  error: unknown
  widget: Widget
  data: MetricsResult | null
  spark?: MetricsResult
  subtitle?: string | null
  collected?: MetricsResult
  sizes?: { result?: MetricsResult }
  compareWhen?: string | null
  words: RangeWords
  registry: Registry
  query: QueryMetricsParams
  products: ShownProduct[]
  // onExpand opens the tile large; a tile without it draws in place.
  onExpand?: () => void
}) {
  if (loading) {
    return (
      <div className="flex h-full flex-col justify-center gap-2">
        <Skeleton className="h-6 w-2/3" />
        <Skeleton className="h-3 w-1/3" />
      </div>
    )
  }
  if (error) {
    return (
      <div
        className="flex h-full items-center justify-center text-center text-xs text-destructive"
        role="alert"
      >
        {queryErrorText(error)}
      </div>
    )
  }
  if (!data) return null
  const asOf = staleAsOf(data)
  const drawn = (
    <WidgetVizView
      viz={widget.viz}
      result={data}
      query={query}
      spark={spark}
      subtitle={subtitle}
      collected={collected}
      sizes={sizes}
      compareWhen={compareWhen}
      words={words}
      products={products}
      registry={registry}
    />
  )
  // A kpi opens large on a click, Enter or Space.
  const view = onExpand ? (
    <button
      type="button"
      onClick={onExpand}
      className="block h-full w-full cursor-zoom-in rounded-md text-left focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
      aria-label={`Open ${widget.title} by day`}
      data-expand
    >
      {drawn}
    </button>
  ) : (
    drawn
  )
  if (!asOf) return view
  const isSeries = data.columns.some((c) => c.kind === "time")
  const projectedFigure = !isSeries && isProjectedMemberFigure(data)
  // A figure or series past its PSPs' known-through marks the staleness date;
  // projected member KPIs say "Projected from <date>" rather than implying a
  // rewound snapshot, and series charts pair it with the shaded band swatch.
  return (
    <div className="flex h-full flex-col gap-1">
      <div className="min-h-0 flex-1">{view}</div>
      <span
        className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground"
        data-as-of={asOf}
      >
        {isSeries ? (
          <span
            aria-hidden
            className="inline-block size-2.5 shrink-0 rounded-[2px] border border-dashed border-muted-foreground/50 bg-muted-foreground/15"
          />
        ) : null}
        <span>
          {projectedFigure ? "Projected from " : "Stale as of "}
          {formatAsOfDate(asOf, data.timezone)}
        </span>
      </span>
    </div>
  )
}

const PROJECTED_KPI_MEASURES = new Set(["members", "net_new_members"])

// isProjectedMemberFigure reports a non-time-series member tile whose headline
// projects forward across the stale window rather than rewinding to known_through.
export function isProjectedMemberFigure(data: MetricsResult): boolean {
  if (data.columns.some((c) => c.kind === "time")) return false
  const measures = data.columns.filter((c) => c.kind === "measure")
  return (
    measures.length > 0 &&
    measures.every((c) => PROJECTED_KPI_MEASURES.has(c.name))
  )
}

// staleAsOf is when a figure or series was last confirmed once 24 hours or
// more behind now (clamping range.to to now when known_through <= now so
// future range endpoints never inflate lag on transient <24h blips).
export function staleAsOf(data: MetricsResult): string | null {
  if (!data.known_through) return null
  const kt = Date.parse(data.known_through)
  if (!Number.isFinite(kt)) return null
  const now = Date.now()
  const rangeEnd = Date.parse(data.range.to)
  const ref =
    kt <= now
      ? Number.isFinite(rangeEnd)
        ? Math.min(rangeEnd, now)
        : now
      : Number.isFinite(rangeEnd)
        ? rangeEnd
        : now
  return Math.max(now - kt, ref - kt) >= 86_400_000 ? data.known_through : null
}

// useShownProducts are the products a tile covers, the same array while
// its products and the page's hold, so its charts are not drawn again.
function useShownProducts(
  query: QueryMetricsParams,
  view: DashboardView
): ShownProduct[] {
  const own = query.filters?.[GROUP_DIM]?.join(",") ?? ""
  const { products, offered } = view
  return React.useMemo(
    () =>
      productsInView(own ? own.split(",") : undefined, { products, offered }),
    [own, products, offered]
  )
}
