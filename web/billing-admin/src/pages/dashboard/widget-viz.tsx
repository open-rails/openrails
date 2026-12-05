import { AdminMessage, useAdminUI } from "#orba/ui-context"
// Viz renderers: kpi (value, change and sparkline), forecast (a figure and
// the figures that reach it), breakdown (a count and its parts), stat,
// line/area/bar
// (shadcn chart on recharts), donut, table. Input is the raw tabular metrics
// result; nothing re-queries client-side. Direction and thresholds come from
// the registry, so any measure draws.
import * as React from "react"
import type { ComponentProps } from "react"
import { useQuery } from "@tanstack/react-query"
import { HugeiconsIcon } from "@hugeicons/react"
import { AnalyticsDownIcon, AnalyticsUpIcon } from "@hugeicons/core-free-icons"
import {
  Area,
  AreaChart,
  Bar,
  CartesianGrid,
  Cell,
  ComposedChart,
  Line,
  LineChart,
  Pie,
  PieChart,
  LabelList,
  ReferenceArea,
  ReferenceLine,
  XAxis,
  YAxis,
} from "recharts"

import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "#orba/components/ui/chart"
import type {
  MetricsResult,
  MetricsThreshold,
  QueryMetricsParams,
  WidgetViz as VizType,
} from "#orba/lib/api/metrics"
import type { ListPage, PSP } from "@openrails/billing-ui/wire"
import { cn } from "#orba/lib/utils"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import { useAdminServices } from "#orba/context"
import { useMerchantConfig } from "#orba/lib/capabilities"
import { addDecimals } from "#orba/lib/format"

import {
  changeAmount,
  changeOf,
  changeLine,
  collectedRevenue,
  donutSlices,
  type DonutSlice,
  chartColor,
  dimValueLabel,
  type DimLabel,
  exactKey,
  isProductDim,
  productDim,
  filteredCurrency,
  groupSeries,
  moved,
  rowCurrency,
  statChange,
  type StatChange,
  undatedPSPs,
  type Drawn,
  type PivotSeries,
  type Pivoted,
  formatBucket,
  formatMeasure,
  funnelSteps,
  indexColumns,
  pivotTimeSeries,
} from "./lib"
import {
  registry as emptyRegistry,
  measureLabel,
  type Registry,
} from "./registry"
import { band, inForce, nearest, reached, severest } from "./levels"
import {
  productLines,
  productName,
  productOrder,
  type ProductLine,
  type ShownProduct,
} from "./products"
import { MerchantUnitsContext, useDeclaredUnits, useUnits } from "./units"
import type { RangeWords } from "./range"

export function WidgetVizView({
  viz,
  result,
  query,
  spark,
  collected,
  words,
  label,
  products,
  registry = emptyRegistry(),
}: {
  viz: VizType
  result: MetricsResult
  query?: QueryMetricsParams
  // spark is a kpi's query by time.
  spark?: MetricsResult
  // products are those the widget covers, in the page's order: a result
  // split by product names them and draws each apart.
  products?: ShownProduct[]
  // words say the page's range and its comparison.
  words?: RangeWords
  // label names a one-series chart's values in its tooltip.
  label?: string
  // collected is a forecast's comparison: what the same renewals brought
  // over the page's range.
  collected?: MetricsResult
  registry?: Registry
}) {
  const units = useDeclaredUnits()
  return (
    <MerchantUnitsContext.Provider value={units}>
      <WidgetVizBody
        viz={viz}
        result={result}
        query={query}
        spark={spark}
        collected={collected}
        words={words}
        label={label}
        products={products}
        registry={registry}
      />
    </MerchantUnitsContext.Provider>
  )
}

function WidgetVizBody({
  viz,
  result,
  query,
  spark,
  collected,
  words,
  label,
  products,
  registry,
}: {
  viz: VizType
  result: MetricsResult
  query?: QueryMetricsParams
  spark?: MetricsResult
  collected?: MetricsResult
  words?: RangeWords
  label?: string
  products?: ShownProduct[]
  registry: Registry
}) {
  const currency = filteredCurrency(query)
  switch (viz) {
    case "kpi":
      return (
        <KpiViz
          result={result}
          spark={spark}
          currency={currency}
          words={words}
          products={products}
          registry={registry}
        />
      )
    case "forecast":
      return (
        <ForecastViz
          result={result}
          collected={collected}
          currency={currency}
          words={words}
          registry={registry}
        />
      )
    case "breakdown":
      return <BreakdownViz result={result} products={products} />
    case "stat":
      return (
        <StatViz
          result={result}
          currency={currency}
          words={words}
          products={products}
          registry={registry}
        />
      )
    case "line":
    case "area":
    case "bar":
      return (
        <TimeSeriesViz
          viz={viz}
          result={result}
          currency={currency}
          label={label}
          products={products}
          registry={registry}
        />
      )
    case "donut":
      return (
        <DonutViz
          result={result}
          currency={currency}
          products={products}
          registry={registry}
        />
      )
    case "table":
      return (
        <TableViz result={result} currency={currency} products={products} />
      )
    case "cohort":
      return (
        <CohortViz result={result} currency={currency} products={products} />
      )
    case "matrix":
      return <MatrixViz result={result} currency={currency} />
    case "funnel":
      return <FunnelViz result={result} query={query} registry={registry} />
    case "heading":
    case "programs":
      return null
  }
}

// keysByID are the PSPs' keys: the same object while they hold, though each
// read of the PSPs tells a moved freshness.
const keysByID = (page: ListPage<PSP>): Record<string, string> =>
  Object.fromEntries(page.data.map((p) => [p.id, p.key]))

// usePSPKeys names a PSP by its key, for those who may read the PSPs; an
// unread PSP keeps its id.
export function usePSPKeys(enabled: boolean): (id: string) => string {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const keys = useQuery({
    ...adminQueries.psps(),
    // The widget raises no toast.
    meta: undefined,
    enabled: config && enabled,
    select: keysByID,
  }).data
  return React.useCallback((id: string) => keys?.[id] ?? id, [keys])
}

// useDimLabel names a dimension's value: a product by its name, a PSP by
// its key when pspKey is given, any other in its own words.
function useDimLabel(
  products?: ShownProduct[],
  pspKey?: (id: string) => string
): DimLabel {
  return React.useCallback(
    (dim, value) =>
      isProductDim(dim)
        ? productName(products, value)
        : dim === "psp" && pspKey && value
          ? pspKey(String(value))
          : dimValueLabel(dim, value),
    [products, pspKey]
  )
}

// perProductSplit says how a result split by product draws when its
// measures count each product's customers apart: apart, each product's
// series on a chart of its own, when more than product splits it; else
// each product's series in its colour. Never stacked on another's.
function perProductSplit(
  columns: MetricsResult["columns"],
  registry: Registry
): "apart" | "coloured" | null {
  const idx = indexColumns(columns)
  if (!productDim(idx.dims)) return null
  if (!registry.perProduct(idx.measures.map((m) => m.name))) return null
  return idx.dims.some((d) => !isProductDim(d.name) && d.name !== "currency")
    ? "apart"
    : "coloured"
}

// unnamed is label without the product: a chart of one product's series
// is named by it.
const unnamed =
  (label: DimLabel): DimLabel =>
  (dim, value) =>
    isProductDim(dim) ? "" : label(dim, value)

// productSeries are series split by product as split draws them: in their
// product's colour when only product splits them, each product its own
// stack.
function productSeries<T extends PivotSeries>(
  series: T[],
  split: "apart" | "coloured" | null,
  products?: ShownProduct[]
): T[] {
  if (!split) return series
  return series.map((s) => ({
    ...s,
    stack: `${s.measure}:${s.product ?? ""}`,
    color:
      split === "coloured"
        ? (products?.find((p) => p.id === s.product)?.color ?? s.color)
        : s.color,
  }))
}

// useDrawn is what a chart draws of result: the same object while refetches
// tell the same figures, so the chart is not drawn again.
function useDrawn(result: MetricsResult): Drawn
function useDrawn(result?: MetricsResult): Drawn | undefined
function useDrawn(result?: MetricsResult): Drawn | undefined {
  const columns = result?.columns
  const rows = result?.rows
  const grain = result?.grain
  const timezone = result?.timezone
  const range = result?.range
  const knownThrough = result?.known_through
  const undated = result ? undatedPSPs(result).length > 0 : false
  return React.useMemo(
    () =>
      columns && rows && range
        ? {
            columns,
            rows,
            grain,
            timezone,
            range,
            known_through: knownThrough,
            undated,
          }
        : undefined,
    [columns, rows, grain, timezone, range, knownThrough, undated]
  )
}

// Recharts animates in script, out of reach of the reduced-motion CSS.
const animate = () =>
  !window.matchMedia?.("(prefers-reduced-motion: reduce)").matches

// useEntrance animates a chart's first drawing only: once drawn, new figures
// redraw it in place.
function useEntrance(): [boolean, () => void] {
  const [entering, setEntering] = React.useState(animate)
  const entered = React.useCallback(() => setEntering(false), [])
  return [entering, entered]
}

// better says whether a change of a measure is good news: null when its
// direction is neutral.
function better(
  registry: Registry,
  measure: string,
  delta: number
): boolean | null {
  switch (registry.direction(measure)) {
    case "up_is_good":
      return delta > 0
    case "down_is_good":
      return delta < 0
    default:
      return null
  }
}

// Change is a figure's change from its comparison in one line: its
// direction, how far (a ratio's points, anything else's percentage) and
// from what, when, coloured by the measure's direction; compact, how far
// alone, the rest on hover.
function Change({
  change,
  unit,
  currency,
  good,
  when,
  compact = false,
}: {
  change: StatChange
  unit?: string
  currency?: string
  good: boolean | null
  when: string
  compact?: boolean
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const shown = moved(change, unit)
  const line = changeLine(change, unit, currency, units)
  const text = compact ? changeAmount(change, unit, currency, units) : line
  return (
    <span
      className={cn(
        "flex items-center gap-1 text-xs font-medium",
        !shown || good === null
          ? "text-muted-foreground"
          : good
            ? "text-settled"
            : "text-failed"
      )}
      title={`${line} ${when}`}
      data-change
    >
      {shown && (
        <HugeiconsIcon
          icon={change.amount > 0 ? AnalyticsUpIcon : AnalyticsDownIcon}
          className="size-3 shrink-0"
          aria-label={adminText(change.amount > 0 ? "Up" : "Down")}
        />
      )}
      <span className="truncate">{text}</span>
    </span>
  )
}

// whenOf says what a figure's change compares with: a level's value a
// range ago, a flow's or a rate's the window before.
function whenOf(
  registry: Registry,
  measure: string,
  words?: RangeWords
): string {
  if (!words) return "before"
  return registry.measure(measure)?.class === "snapshot"
    ? words.ago
    : words.previous
}

// KpiViz is a tile's value over the range (a snapshot at its end), its
// change against the comparison coloured by the measure's direction, and a
// sparkline of the same query by time.
function KpiViz({
  result,
  spark,
  currency: fallback,
  words,
  products,
  registry,
}: {
  result: MetricsResult
  spark?: MetricsResult
  currency?: string
  words?: RangeWords
  products?: ShownProduct[]
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  // Split by product, each product is a line of its own: one product's is
  // the tile's figure.
  const lines = React.useMemo(
    () => productLines(result, products),
    [result, products]
  )
  const split = !!lines && lines.length > 1
  const row = lines ? lines[0]?.rows[0] : result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  // A program's ratio reads its level from the dispute monitor, whose
  // minimum counts the ratio alone does not know.
  const program = primary ? registry.measure(primary.name)?.program : undefined
  // The range's last instant: its ratio is read against the levels in force
  // then, in the month the monitor counts.
  const last = Date.parse(result.range.to) - 1
  const end = new Date(last).toISOString()
  const monitor = useMonitorLevel(program, end)
  const measure = result.columns.find((c) => c.kind === "measure")?.name
  const levels = React.useMemo(
    () => (measure ? inForce(registry.thresholds(measure), last) : []),
    [registry, measure, last]
  )
  const sparkDrawn = useDrawn(spark)
  const line = React.useMemo(
    () => (sparkDrawn ? pivotTimeSeries(sparkDrawn, fallback) : undefined),
    [sparkDrawn, fallback]
  )
  const sparkSeries = React.useMemo(
    () => sparkLines(line, lines, primary?.name, currency),
    [line, lines, primary?.name, currency]
  )
  const drawn =
    line && sparkSeries.length > 0 && line.data.length > 1 ? line : null
  if (!primary) return <Empty label={adminText("No measure")} />
  if (split && lines)
    return (
      <div className="flex h-full flex-col justify-between gap-1">
        <ProductFigures
          result={result}
          lines={lines}
          measure={primary}
          currency={fallback}
          words={words}
          registry={registry}
        />
        {drawn ? <Sparkline data={drawn.data} series={sparkSeries} /> : null}
      </div>
    )
  const value = figure(
    row,
    { ...primary, class: registry.measure(primary.name)?.class },
    currency,
    units
  )
  const change = row ? statChange(result, row, primary.index) : null
  const direction = registry.direction(primary.name)
  const reading = row ? Number(row[primary.index] ?? NaN) : NaN
  const passed = reached(levels, reading, direction)
  const crossed = program
    ? levels.find((l) => l.label === monitor?.replaceAll("_", " "))
    : passed
  // The severest level reads as failed, any other as held.
  const tone = crossed
    ? crossed === severest(levels, direction)
      ? "text-failed"
      : "text-held"
    : undefined
  const ahead = nearest(levels, direction)
  return (
    <div className="flex h-full flex-col justify-between gap-1">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
        <span
          className={cn(
            "text-2xl font-semibold tabular-nums @min-[12rem]/tile:text-3xl",
            tone
          )}
          data-headline
        >
          {value}
        </span>
        {!lines && result.rows.length > 1 ? (
          <span className="text-xs text-muted-foreground">
            +{result.rows.length - 1}
            <AdminMessage id={" more"} />
          </span>
        ) : null}
      </div>
      {change !== null ? (
        <Change
          change={change}
          unit={primary.unit}
          currency={currency}
          good={better(registry, primary.name, change.amount)}
          when={whenOf(registry, primary.name, words)}
        />
      ) : null}
      {levels.length > 0 ? (
        // One line: the level reached, or the first one ahead; the levels in
        // force on hover and as dashed lines in the sparkline.
        <span
          className={cn(
            "truncate text-[0.6875rem] tabular-nums",
            crossed ? cn("font-medium", tone) : "text-muted-foreground"
          )}
          title={`${adminText("Levels in force at the range's end: ")}${levels
            .map((t) => `${t.label} ${formatMeasure(t.value, primary.unit)}`)
            .join(" · ")}`}
        >
          {crossed ? (
            <>
              <AdminMessage id={"Reached "} />
              {crossed.label} {formatMeasure(crossed.value, primary.unit)}
            </>
          ) : passed ? (
            <>
              <AdminMessage id={"Past "} />
              {passed.label} {formatMeasure(passed.value, primary.unit)}
              <AdminMessage id={"; minimums not met"} />
            </>
          ) : (
            <>
              <AdminMessage
                id={direction === "up_is_good" ? "Above " : "Below "}
              />
              {ahead!.label} {formatMeasure(ahead!.value, primary.unit)}
            </>
          )}
        </span>
      ) : null}
      {drawn ? (
        <Sparkline data={drawn.data} series={sparkSeries} thresholds={levels} />
      ) : null}
    </div>
  )
}

// sparkLines are what a kpi's sparkline draws of its measure: each
// product in its colour when split, else the figure in its currency.
function sparkLines(
  line: Pivoted | undefined,
  lines: ProductLine[] | null,
  measure: string | undefined,
  currency: string | undefined
): { key: string; color: string }[] {
  if (!line || !measure) return []
  if (lines && lines.length > 1)
    return productOrder(
      line.series.filter((s) => s.measure === measure),
      (s) => s.product,
      lines.map((l) => l.product)
    ).map((s) => ({
      key: s.key,
      color:
        lines.find((l) => l.product.id === s.product)?.product.color ??
        chartColor(0),
    }))
  const own = line.series.find(
    (s) =>
      s.measure === measure &&
      (!currency || !s.currency || s.currency === currency)
  )
  return own ? [{ key: own.key, color: chartColor(0) }] : []
}

// figure is a tile's value in its row; with no row a count is zero, money
// with no currency and a rate unknown.
function figure(
  row: MetricsResult["rows"][number] | undefined,
  measure: { index: number; unit?: string; class?: string },
  currency: string | undefined,
  units: ReturnType<typeof useUnits>
): string {
  // A ratio or a median of nothing is unknown, whatever its unit.
  if (
    !row &&
    ((measure.unit === "money" && !currency) ||
      measure.unit === "ratio" ||
      measure.class === "ratio" ||
      measure.class === "median")
  )
    return "—"
  return formatMeasure(
    row ? row[measure.index] : 0,
    measure.unit,
    currency,
    units
  )
}

// ProductFigures are a figure split by product, a line each: the product
// in its colour, its figure and, compared, its change.
function ProductFigures({
  result,
  lines,
  measure,
  currency: fallback,
  words,
  registry,
}: {
  result: MetricsResult
  lines: ProductLine[]
  measure: { name: string; index: number; unit?: string }
  currency?: string
  words?: RangeWords
  registry: Registry
}) {
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const when = whenOf(registry, measure.name, words)
  return (
    <ProductList
      items={lines.map(({ product, rows }) => {
        const row = rows[0]
        const currency = row ? rowCurrency(row, idx, fallback) : fallback
        const change = row ? statChange(result, row, measure.index) : null
        return {
          product,
          value: figure(
            row,
            { ...measure, class: registry.measure(measure.name)?.class },
            currency,
            units
          ),
          change:
            change !== null ? (
              <Change
                compact
                change={change}
                unit={measure.unit}
                currency={currency}
                good={better(registry, measure.name, change.amount)}
                when={when}
              />
            ) : null,
        }
      })}
    />
  )
}

// ProductList is a figure per product: the product in its colour, its
// figure and what follows it, scrolling when the tile is short of room.
function ProductList({
  items,
}: {
  items: {
    product: ShownProduct
    value: string
    change?: React.ReactNode
  }[]
}) {
  return (
    <div
      className="flex min-h-0 flex-col gap-0.5 overflow-y-auto"
      data-products
    >
      {items.map(({ product, value, change }) => (
        <div
          key={product.id}
          className="grid grid-cols-[minmax(0,1fr)_auto_auto] items-baseline gap-x-2"
          data-product={product.id}
        >
          <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
            <span
              aria-hidden
              className="size-2 shrink-0 rounded-full"
              style={{ background: product.color }}
            />
            <span className="truncate" title={product.name}>
              {product.name}
            </span>
          </span>
          <span
            className="text-base font-semibold tabular-nums"
            data-product-value
          >
            {value}
          </span>
          <span className="min-w-0">{change}</span>
        </div>
      ))}
    </div>
  )
}

// Headline is a tile's figure; the tile's info says what it is.
function Headline({ value, more = 0 }: { value: string; more?: number }) {
  return (
    <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
      <span
        className="text-2xl font-semibold tabular-nums @min-[12rem]/tile:text-3xl"
        data-headline
      >
        {value}
      </span>
      {more > 0 ? (
        <span className="text-xs text-muted-foreground">
          +{more}
          <AdminMessage id={" more"} />
        </span>
      ) : null}
    </div>
  )
}

// ForecastViz is the first measure's figure over the result's range ahead,
// against what the same renewals brought over the page's range (collected);
// the money that reaches it and the rates it assumes are in the tile's
// info. A figure without its rates is unknown ("—"), with what it needs.
function ForecastViz({
  result,
  collected,
  currency: fallback,
  words,
  registry,
}: {
  result: MetricsResult
  collected?: MetricsResult
  currency?: string
  words?: RangeWords
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const figure = idx.measures[0]
  if (!figure) return <Empty label={adminText("No measure")} />
  const row = result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const cell = (name: string) => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  const value = cell(figure.name)
  const has = (name: string) => idx.measures.some((m) => m.name === name)
  const needs = !row
    ? "Nothing due"
    : value !== null
      ? null
      : has("expected_cancel_rate") && cell("expected_cancel_rate") === null
        ? "Needs subscriber history"
        : "Needs renewal history"
  const change =
    value !== null && collected
      ? changeOf(value, collectedRevenue(collected))
      : null
  return (
    <div className="flex h-full flex-col gap-1">
      <Headline
        value={formatMeasure(value, figure.unit, currency, units)}
        more={result.rows.length - 1}
      />
      {change ? (
        <Change
          change={change}
          unit={figure.unit}
          currency={currency}
          good={better(registry, figure.name, change.amount)}
          when={`${adminText("collected")} ${words?.last ?? ""}`.trim()}
        />
      ) : null}
      {needs ? (
        <span className="text-xs text-muted-foreground" data-unknown-reason>
          {adminText(needs)}
        </span>
      ) : null}
    </div>
  )
}

// BreakdownViz is a count's total; its count at each value of its one
// dimension is in the tile's info. Split by product, each product's total
// is a line of its own: products' counts are never summed.
function BreakdownViz({
  result,
  products,
}: {
  result: MetricsResult
  products?: ShownProduct[]
}) {
  const { text: adminText } = useAdminUI()
  const idx = indexColumns(result.columns)
  const measure = idx.measures[0]
  if (!measure) return <Empty label={adminText("No measure")} />
  const total = (rows: MetricsResult["rows"]) =>
    rows.reduce((sum, row) => sum + Number(row[measure.index] ?? 0), 0)
  const lines = productLines(result, products)
  if (lines && lines.length > 1)
    return (
      <ProductList
        items={lines.map(({ product, rows }) => ({
          product,
          value: formatMeasure(total(rows), measure.unit),
        }))}
      />
    )
  return (
    <Headline
      value={
        result.rows.length
          ? formatMeasure(total(result.rows), measure.unit)
          : "—"
      }
    />
  )
}

// useMonitorLevel is the severest level the dispute monitor computed for
// program in the month at falls in, across the merchant's PSPs; undefined
// without a program or a level.
function useMonitorLevel(program: string | undefined, at: string) {
  const { adminQueries } = useAdminServices()
  const { data } = useQuery({
    ...adminQueries.disputePrograms(at),
    enabled: Boolean(program),
    meta: undefined,
  })
  const order = ["warning", "excessive", "high_excessive"]
  return (data?.data ?? [])
    .filter((s) => s.program === program && s.level !== "none")
    .map((s) => s.level)
    .sort((a, b) => order.indexOf(a) - order.indexOf(b))
    .at(-1)
}

// A sparkline draws its measure's levels in force (the networks' dispute
// levels), unlabelled.
const Sparkline = React.memo(function Sparkline({
  data,
  series,
  thresholds = [],
}: {
  data: Record<string, number | string | null>[]
  // series are the lines drawn, each in its colour.
  series: { key: string; color: string }[]
  thresholds?: MetricsThreshold[]
}) {
  const [entering, entered] = useEntrance()
  const config: ChartConfig = Object.fromEntries(
    series.map((s) => [s.key, { color: s.color }])
  )
  const domain = React.useMemo<[number, number] | [number, "auto"]>(() => {
    if (thresholds.length > 0) return [0, "auto"]
    let min = Infinity
    let max = -Infinity
    for (const row of data) {
      for (const s of series) {
        const v = row[s.key]
        if (typeof v === "number" && Number.isFinite(v)) {
          if (v < min) min = v
          if (v > max) max = v
        }
      }
    }
    if (!Number.isFinite(min) || !Number.isFinite(max)) return [0, "auto"]
    if (min === max) {
      if (min === 0) return [0, 1]
      const pad = Math.abs(min) * 0.1
      return [min - pad, max + pad]
    }
    const pad = (max - min) * 0.1
    const low = min >= 0 ? Math.max(0, min - pad) : min - pad
    return [low, max + pad]
  }, [data, series, thresholds.length])
  return (
    <ChartContainer
      config={config}
      className="pointer-events-none aspect-auto h-10 w-full"
      aria-hidden
      data-sparkline
    >
      <LineChart data={data} margin={{ left: 0, right: 0, top: 2, bottom: 2 }}>
        <YAxis hide domain={domain} />
        {thresholds.map((t) => (
          <ReferenceLine
            key={t.value}
            y={t.value}
            stroke="var(--failed)"
            strokeOpacity={0.5}
            strokeDasharray="2 2"
            ifOverflow="extendDomain"
          />
        ))}
        {series.map((s) => (
          <Line
            key={s.key}
            dataKey={s.key}
            type="monotone"
            stroke={s.color}
            strokeWidth={1.5}
            dot={false}
            activeDot={false}
            connectNulls
            isAnimationActive={entering}
            onAnimationEnd={entered}
          />
        ))}
      </LineChart>
    </ChartContainer>
  )
})

function Empty({ label }: { label: string }) {
  return (
    <div className="flex h-full min-h-16 items-center justify-center text-sm text-muted-foreground">
      {label}
    </div>
  )
}

function StatViz({
  result,
  currency: fallback,
  words,
  products,
  registry,
}: {
  result: MetricsResult
  currency?: string
  words?: RangeWords
  products?: ShownProduct[]
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()

  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label={adminText("No measure")} />
  if (result.rows.length === 0) {
    // No rows and no currency filter: a money total has no currency to be
    // zero in, so it reads as no value rather than a sentence.
    return (
      <div className="text-2xl font-semibold tabular-nums @min-[12rem]/tile:text-3xl">
        {primary.unit === "money" && !fallback
          ? "—"
          : formatMeasure(0, primary.unit, fallback, units)}
      </div>
    )
  }
  // One rendered value per row (rows differ by dims — usually currency).
  const rows = result.rows.slice(0, 3)
  const when = whenOf(registry, primary.name, words)
  return (
    <div className="flex h-full flex-col justify-center gap-1">
      {rows.map((row, i) => {
        const currency = rowCurrency(row, idx, fallback)
        const change = statChange(result, row, primary.index)
        const dimLabel =
          rows.length > 1
            ? idx.dims
                .map((d) =>
                  isProductDim(d.name)
                    ? productName(products, row[d.index])
                    : String(row[d.index] ?? "")
                )
                .filter(Boolean)
                .join(" ·")
            : ""
        return (
          <div
            key={i}
            className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5"
          >
            <span
              className={cn(
                "font-semibold tabular-nums",
                // A narrow tile steps the figure down so a four-digit amount
                // still fits on one line.
                rows.length > 1
                  ? "text-lg"
                  : "text-2xl @min-[12rem]/tile:text-3xl"
              )}
            >
              {formatMeasure(row[primary.index], primary.unit, currency, units)}
            </span>
            {dimLabel ? (
              <span className="text-xs text-muted-foreground">{dimLabel}</span>
            ) : null}
            {change !== null ? (
              <span className="basis-full">
                <Change
                  change={change}
                  unit={primary.unit}
                  currency={currency}
                  good={better(registry, primary.name, change.amount)}
                  when={when}
                />
              </span>
            ) : null}
          </div>
        )
      })}
      {result.rows.length > 3 ? (
        <span className="text-xs text-muted-foreground">
          +{result.rows.length - 3}
          <AdminMessage id={" more"} />
        </span>
      ) : null}
    </div>
  )
}

// seriesLabel names a series for people: a bare measure key
// (mrr_movements) reads "MRR movements"; a series by dimension reads its
// values as pivotTimeSeries words them.
function seriesLabel(series?: PivotSeries): string | undefined {
  if (!series) return undefined
  return series.label === series.measure
    ? humanizeColumn(series.label)
    : series.label
}

// MetricTooltip formats a hovered value from the exact wire cell the series
// row carries under exactKey (a money decimal string), falling back to the
// plotted Number only for series that never had one. Exported for tests.
export function MetricTooltip({
  series,
  ...props
}: ComponentProps<typeof ChartTooltipContent> & { series: PivotSeries[] }) {
  const units = useUnits()
  return (
    <ChartTooltipContent
      {...props}
      formatter={(value, name, item) => {
        const found = series.find((s) => s.key === String(name))
        const matched = found ?? series[0]
        // item.payload is the pivoted row, which carries each series' exact
        // wire cell beside the Number recharts plots.
        const row = (item as { payload?: unknown }).payload
        const exact =
          row && typeof row === "object"
            ? (row as Record<string, unknown>)[exactKey(String(name))]
            : undefined
        const cell =
          typeof exact === "string" || typeof exact === "number"
            ? exact
            : Number(value)
        return (
          <div className="flex w-full items-center justify-between gap-3">
            <span className="text-muted-foreground">
              {seriesLabel(found) ?? name}
            </span>
            <span className="font-mono font-medium tabular-nums">
              {formatMeasure(cell, matched?.unit, matched?.currency, units)}
            </span>
          </div>
        )
      }}
    />
  )
}

// formatAxisTick compacts large money values on chart Y-axes (e.g. $12K,
// $1.5M) while keeping tooltips and smaller amounts at full precision.
function formatAxisTick(
  v: number,
  unit: string | undefined,
  currency: string | undefined,
  units: ReturnType<typeof useUnits>
): string {
  if (unit === "money" && currency && Math.abs(v) >= 1_000) {
    const code = currency.trim().toUpperCase()
    const merchantUnit = units[code]
    if (merchantUnit) {
      const compact = new Intl.NumberFormat(undefined, {
        notation: "compact",
        maximumFractionDigits: 1,
      }).format(v)
      return `${compact} ${merchantUnit.name}`
    }
    if (
      /^[A-Z]{3}$/.test(code) &&
      Intl.supportedValuesOf("currency").includes(code)
    ) {
      return new Intl.NumberFormat(undefined, {
        style: "currency",
        currency: code,
        notation: "compact",
        maximumFractionDigits: 1,
      }).format(v)
    }
    const compact = new Intl.NumberFormat(undefined, {
      notation: "compact",
      maximumFractionDigits: 1,
    }).format(v)
    return `${compact} ${code}`
  }
  return formatMeasure(v, unit, currency, units)
}

// rateAxisTop is a rate axis's top: a quarter above the highest value, up to
// the next whole step of its leading digit (a 52% peak tops at 70%), never
// past 100% unless a value is.
function rateAxisTop(max: number): number {
  if (max > 1) return Math.ceil(max * 10.2) / 10
  const raw = max * 1.25
  const step = 10 ** Math.floor(Math.log10(raw))
  return Math.min(1, Number((Math.ceil(raw / step) * step).toPrecision(12)))
}

function TimeSeriesViz({
  viz,
  result,
  currency,
  label,
  products,
  registry,
}: {
  viz: "line" | "area" | "bar"
  result: MetricsResult
  currency?: string
  // label names a one-series chart's values.
  label?: string
  products?: ShownProduct[]
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()

  const drawn = useDrawn(result)
  const dimLabel = useDimLabel(products)
  // A measure counting each product's customers apart draws each product
  // apart: on a chart of its own when something else splits it too, else
  // in its colour; never stacked on another product's.
  const { data, series, apart } = React.useMemo(() => {
    const split = perProductSplit(drawn.columns, registry)
    const pivoted = pivotTimeSeries(
      drawn,
      currency,
      split === "apart" ? unnamed(dimLabel) : dimLabel
    )
    const series = productSeries(pivoted.series, split, products)
    return {
      data: pivoted.data,
      series: label && series.length === 1 ? [{ ...series[0], label }] : series,
      apart: split === "apart",
    }
  }, [drawn, currency, dimLabel, registry, products, label])
  const groups = React.useMemo(
    () =>
      apart
        ? productOrder(
            groupSeries(series, (id) => productName(products, id)),
            (g) => g.product,
            products
          )
        : groupSeries(series),
    [series, apart, products]
  )
  if (data.length === 0 || series.length === 0)
    return <Empty label={adminText("No data in range")} />
  if (groups.length === 1)
    return (
      <TimeSeriesChart
        viz={viz}
        data={data}
        series={series}
        registry={registry}
        rangeEnd={drawn.range.to}
        incompleteFrom={drawn.known_through}
      />
    )
  return (
    <div className="flex h-full flex-col gap-4 overflow-auto">
      {groups.map((group) => (
        <section
          key={group.key}
          className="min-h-44 shrink-0"
          data-product={group.product}
        >
          <div className="mb-1 text-xs font-medium text-muted-foreground">
            {group.label}
          </div>
          <div className="h-36">
            <TimeSeriesChart
              viz={viz}
              data={data}
              series={group.series}
              registry={registry}
              rangeEnd={drawn.range.to}
              incompleteFrom={drawn.known_through}
            />
          </div>
        </section>
      ))}
    </div>
  )
}

// A chart takes only what it draws, each the same object while it holds, so a
// refetch telling the same figures neither draws nor animates it again.
const TimeSeriesChart = React.memo(function TimeSeriesChart({
  viz,
  data,
  series,
  registry,
  rangeEnd,
  incompleteFrom,
}: Pivoted & {
  viz: "line" | "area" | "bar"
  registry: Registry
  rangeEnd?: string
  // incompleteFrom is where the total turns unknown: buckets from the one
  // holding it are hatched and their points missing, never a drop to zero.
  incompleteFrom?: string | null
}) {
  const units = useUnits()
  const hatchId = `incomplete-hatch-${React.useId().replace(/[^a-zA-Z0-9_-]/g, "")}`
  const [entering, entered] = useEntrance()
  const config: ChartConfig = {}
  const color = (s: PivotSeries, i: number) => s.color ?? chartColor(i)
  series.forEach((s, i) => {
    config[s.key] = { label: seriesLabel(s), color: color(s, i) }
  })
  const unit = series[0]?.unit
  const tickFormatter = (v: number) =>
    formatAxisTick(v, unit, series[0]?.currency, units)
  // A measure's levels (a network's dispute program levels) cross its line,
  // each bucket against the levels in force at its middle, so a month in any
  // timezone reads its own month's; alone on its chart, each level shades
  // the band towards worse.
  const moments = data.map((row, i) => {
    const start = Date.parse(String(row.bucketISO))
    const next = data[i + 1]?.bucketISO
    const end = next ? Date.parse(String(next)) : Date.parse(rangeEnd ?? "")
    return Number.isFinite(end) ? (start + end) / 2 : start
  })
  const measures = [...new Set(series.map((s) => s.measure))]
  const levelled = measures
    .map((measure) => ({
      measure,
      direction: registry.direction(measure),
      prefix: measures.length > 1 ? `${measureLabel(measure)} ` : "",
      byRow: moments.map((at) => inForce(registry.thresholds(measure), at)),
    }))
    .filter((l) => l.byRow.some((levels) => levels.length > 0))
  const peak = Math.max(
    0,
    ...series.flatMap((s) => data.map((row) => Number(row[s.key] ?? 0))),
    ...levelled.flatMap((l) => l.byRow.flat().map((t) => t.value))
  )
  const top = peak > 0 ? rateAxisTop(peak) : 1
  const bands = levelled.length === 1
  const plotted = levelled.length
    ? data.map((row, r) => {
        const out: Record<string, unknown> = { ...row }
        for (const l of levelled)
          l.byRow[r].forEach((t, i) => {
            out[`level:${l.measure}:${t.label}`] = t.value
            if (bands)
              out[`band:${l.measure}:${t.label}`] = band(
                l.byRow[r],
                i,
                l.direction,
                top
              )
          })
        return out
      })
    : data
  const thresholds = levelled.flatMap((l) => {
    const labels = [
      ...new Map(l.byRow.flat().map((t) => [t.label, t])).values(),
    ].sort((a, b) => a.value - b.value)
    const worst = severest(labels, l.direction)?.label
    return labels.flatMap((t) => {
      const tone = t.label === worst ? "var(--failed)" : "var(--held)"
      const key = `${l.measure}:${t.label}`
      const last = l.byRow.findLastIndex((levels) =>
        levels.some((x) => x.label === t.label)
      )
      return [
        bands ? (
          <Area
            key={`band:${key}`}
            dataKey={`band:${key}`}
            type="step"
            stroke="none"
            fill={tone}
            fillOpacity={t.label === worst ? 0.1 : 0.07}
            isAnimationActive={false}
            activeDot={false}
            tooltipType="none"
            legendType="none"
          />
        ) : null,
        <Line
          key={`level:${key}`}
          dataKey={`level:${key}`}
          type="step"
          stroke={tone}
          strokeWidth={1}
          strokeDasharray="4 4"
          dot={false}
          activeDot={false}
          isAnimationActive={false}
          tooltipType="none"
          legendType="none"
        >
          <LabelList
            dataKey={`level:${key}`}
            content={(props: { index?: number; x?: unknown; y?: unknown }) =>
              props.index === last ? (
                <text
                  x={Number(props.x)}
                  y={Number(props.y) - 4}
                  textAnchor="end"
                  fontSize={10}
                  fill="var(--muted-foreground)"
                >
                  {l.prefix + t.label}
                </text>
              ) : null
            }
          />
        </Line>,
      ]
    })
  })
  const chartProps = {
    data,
    margin: {
      left: 4,
      right: 4,
      top: levelled.length > 0 ? 16 : 4,
      bottom: 0,
    },
  }
  const first = incompleteFrom
    ? data.findLastIndex((row) => String(row.bucketISO) <= incompleteFrom)
    : -1
  const hatch =
    incompleteFrom && data.length > 0 ? (
      <>
        <defs>
          <pattern
            id={hatchId}
            width="6"
            height="6"
            patternUnits="userSpaceOnUse"
            patternTransform="rotate(45)"
          >
            <line
              x1="0"
              y1="0"
              x2="0"
              y2="6"
              stroke="var(--muted-foreground)"
              strokeOpacity={0.35}
            />
          </pattern>
        </defs>
        <ReferenceArea
          x1={data[Math.max(first, 0)].bucket as string}
          x2={data[data.length - 1].bucket as string}
          fill={`url(#${hatchId})`}
          fillOpacity={1}
          ifOverflow="extendDomain"
        />
      </>
    ) : null
  const axes = (
    <>
      {hatch}
      <CartesianGrid vertical={false} strokeOpacity={0.4} />
      <XAxis
        dataKey="bucket"
        tickLine={false}
        axisLine={false}
        tickMargin={6}
        minTickGap={24}
      />
      <YAxis
        tickLine={false}
        axisLine={false}
        width={unit === "money" ? 80 : 52}
        tickFormatter={tickFormatter}
        // Counts are whole numbers; a rate never passes 100%, and an all-zero
        // rate would otherwise get Recharts' default 0–4 (400%) scale.
        allowDecimals={unit === "money" || unit === "ratio" || unit === "days"}
        domain={
          unit === "ratio"
            ? levelled.length
              ? [0, top]
              : [0, (max: number) => (max > 0 ? rateAxisTop(max) : 1)]
            : undefined
        }
      />
    </>
  )
  const tooltip = <ChartTooltip content={<MetricTooltip series={series} />} />
  // Signed stacked bars (MRR movements, cash by kind) draw their net: one
  // line per stack whose series go both ways.
  const stackOf = (s: PivotSeries) => s.stack ?? s.measure
  const nets =
    viz === "bar"
      ? [...new Set(series.map(stackOf))].flatMap((stack) => {
          const parts = series.filter((s) => stackOf(s) === stack)
          const signed =
            parts.length > 1 &&
            data.some((row) =>
              parts.some((s) => Number(row[s.key] ?? 0) < 0)
            ) &&
            data.some((row) => parts.some((s) => Number(row[s.key] ?? 0) > 0))
          return signed
            ? [
                {
                  ...parts[0],
                  key: `net:${stack}`,
                  label: "Net",
                  dimensions: [],
                  parts,
                },
              ]
            : []
        })
      : []
  const barProps = {
    ...chartProps,
    data: nets.length
      ? data.map((row) => {
          const out = { ...row }
          for (const n of nets) {
            out[n.key] = n.parts.reduce(
              (sum, s) => sum + Number(row[s.key] ?? 0),
              0
            )
            if (n.unit === "money") {
              let exactSum: string | null = "0"
              for (const s of n.parts) {
                const raw = row[exactKey(s.key)]
                if (typeof raw === "string") {
                  exactSum =
                    exactSum !== null ? addDecimals(exactSum, raw) : null
                } else if (raw !== 0) {
                  exactSum = null
                }
              }
              if (exactSum !== null) out[exactKey(n.key)] = exactSum
            }
          }
          return out
        })
      : data,
  }
  const netTooltip = nets.length ? (
    <ChartTooltip content={<MetricTooltip series={[...series, ...nets]} />} />
  ) : (
    tooltip
  )
  if (nets.length)
    for (const n of nets)
      config[n.key] = { label: n.label, color: "var(--foreground)" }
  // A series apart by a dimension is named by its value, even alone.
  const legend =
    series.length > 1 || series.some((s) => s.dimensions.length > 0) ? (
      <ChartLegend
        content={<ChartLegendContent className="flex-wrap gap-x-4 gap-y-1" />}
      />
    ) : null
  return (
    <ChartContainer
      config={config}
      className="h-full min-h-24 w-full"
      data-unknown-from={incompleteFrom ?? undefined}
    >
      {viz === "line" ? (
        <ComposedChart {...chartProps} data={plotted}>
          {axes}
          {tooltip}
          {legend}
          {thresholds}
          {series.map((s, i) => (
            <Line
              key={s.key}
              dataKey={s.key}
              type="monotone"
              stroke={color(s, i)}
              strokeWidth={2}
              // A rate's empty buckets are gaps; dots keep a lone value visible.
              connectNulls={s.unit === "ratio"}
              isAnimationActive={entering}
              onAnimationEnd={entered}
              dot={s.unit === "ratio" ? { r: 2.5 } : false}
            />
          ))}
        </ComposedChart>
      ) : viz === "area" ? (
        // Signed values stack apart: refunds below the axis, sales above.
        <AreaChart {...chartProps} stackOffset="sign">
          {axes}
          {tooltip}
          {legend}
          {series.map((s, i) => (
            <Area
              key={s.key}
              dataKey={s.key}
              type="monotone"
              stackId={stackOf(s)}
              stroke={color(s, i)}
              fill={color(s, i)}
              fillOpacity={0.35}
              isAnimationActive={entering}
              onAnimationEnd={entered}
            />
          ))}
        </AreaChart>
      ) : (
        <ComposedChart {...barProps} stackOffset="sign">
          {axes}
          {netTooltip}
          {legend}
          {series.map((s, i) => (
            <Bar
              key={s.key}
              dataKey={s.key}
              stackId={stackOf(s)}
              fill={color(s, i)}
              radius={2}
              isAnimationActive={entering}
              onAnimationEnd={entered}
            />
          ))}
          {nets.map((n) => (
            <Line
              key={n.key}
              dataKey={n.key}
              type="monotone"
              stroke="var(--foreground)"
              strokeWidth={1.5}
              dot={{ r: 2 }}
              isAnimationActive={entering}
              onAnimationEnd={entered}
            />
          ))}
        </ComposedChart>
      )}
    </ChartContainer>
  )
})

// DonutViz is a count's parts; split by product as well, a measure that
// counts each product's customers apart draws a donut per product.
function DonutViz({
  result,
  currency,
  products,
  registry,
}: {
  result: MetricsResult
  currency?: string
  products?: ShownProduct[]
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()

  const { columns, rows } = result
  const idx = indexColumns(columns)
  const primary = idx.measures[0]
  const pspKey = usePSPKeys(idx.dims.some((d) => d.name === "psp"))
  const label = useDimLabel(products, pspKey)
  const groups = React.useMemo(() => {
    const split = perProductSplit(columns, registry)
    const slices = donutSlices(
      { columns, rows },
      currency,
      split === "apart" ? unnamed(label) : label
    )
    const drawn = productSeries(slices, split, products)
    return split === "apart"
      ? productOrder(
          groupSeries(drawn, (id) => productName(products, id)),
          (g) => g.product,
          products
        )
      : groupSeries(drawn)
  }, [columns, rows, currency, label, registry, products])
  if (!primary) return <Empty label={adminText("No measure")} />
  if (groups.length === 0)
    return <Empty label={adminText("No data in range")} />
  return (
    <div className="flex h-full flex-col gap-4 overflow-auto">
      {groups.map((group) => (
        <DonutChart
          key={group.key}
          label={group.label}
          product={group.product}
          slices={group.series}
          several={groups.length > 1}
        />
      ))}
    </div>
  )
}

const DonutChart = React.memo(function DonutChart({
  label,
  product,
  slices,
  several,
}: {
  label: string
  product?: string
  slices: DonutSlice[]
  several: boolean
}) {
  const [entering, entered] = useEntrance()
  const config: ChartConfig = {}
  slices.forEach((slice, i) => {
    config[slice.key] = {
      label: slice.label,
      color: slice.color ?? chartColor(i),
    }
  })
  return (
    <section
      className={several ? "min-h-44 shrink-0" : "h-full"}
      data-product={product}
    >
      {several && (
        <div className="mb-1 text-xs font-medium text-muted-foreground">
          {label}
        </div>
      )}
      <ChartContainer
        config={config}
        className={several ? "h-36 w-full" : "h-full min-h-24 w-full"}
      >
        <PieChart>
          <ChartTooltip
            content={<MetricTooltip series={slices} nameKey="key" />}
          />
          <ChartLegend
            content={
              <ChartLegendContent
                nameKey="key"
                className="flex-wrap gap-x-4 gap-y-1"
              />
            }
          />
          <Pie
            data={slices}
            dataKey="value"
            nameKey="key"
            innerRadius="55%"
            isAnimationActive={entering}
            onAnimationEnd={entered}
            stroke="var(--card)"
            strokeWidth={2}
          >
            {slices.map((slice, i) => (
              <Cell key={slice.key} fill={slice.color ?? chartColor(i)} />
            ))}
          </Pie>
        </PieChart>
      </ChartContainer>
    </section>
  )
})

// FunnelViz draws a count by ordered steps: each bar is the rows that reached
// its step or went further, with its share of the first step and of the one
// before.
function FunnelViz({
  result,
  query,
  registry,
}: {
  result: MetricsResult
  query?: QueryMetricsParams
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const dim = indexColumns(result.columns).dims.find(
    (d) => d.name !== "currency"
  )
  const order = dim
    ? (registry.values(query?.measures ?? [], dim.name) ?? [])
    : []
  const steps = funnelSteps(result, order)
  if (steps.length === 0 || steps[0].value === 0)
    return <Empty label={adminText("No data in range")} />
  return (
    <ol className="flex h-full flex-col justify-center gap-2 overflow-auto">
      {steps.map((step) => (
        <li
          key={step.key}
          className="grid grid-cols-[6rem_1fr_7rem] items-center gap-2 text-xs"
        >
          <span className="truncate">{humanizeColumn(step.key)}</span>
          <span className="h-5 w-full">
            <span
              className="block h-full rounded-sm"
              style={{
                width: `${Math.max(1, (step.ofFirst ?? 0) * 100)}%`,
                background: chartColor(0),
              }}
            />
          </span>
          <span className="text-right text-muted-foreground tabular-nums">
            {step.value.toLocaleString()}
            {step.fromPrevious === null
              ? ""
              : ` · ${(step.fromPrevious * 100).toFixed(1)}%`}
          </span>
        </li>
      ))}
    </ol>
  )
}

// humanizeColumn turns a result column name (first_failure_reason) into a
// label (First failure reason).
const humanizeColumn = measureLabel

function TableViz({
  result,
  currency: fallback,
  products,
}: {
  result: MetricsResult
  currency?: string
  products?: ShownProduct[]
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  // A PSP reads as its key, for those who may read the PSPs.
  const pspKey = usePSPKeys(result.columns.some((c) => c.name === "psp"))

  const idx = indexColumns(result.columns)
  if (result.rows.length === 0)
    return <Empty label={adminText("No data in range")} />
  return (
    <div className="h-full overflow-auto [&>[data-slot=table-container]]:overflow-visible">
      <Table>
        <TableHeader className="sticky top-0 z-10 bg-card [&_th]:bg-card">
          <TableRow className="hover:bg-transparent">
            {result.columns.map((c) => (
              <TableHead
                key={c.name}
                className={cn(
                  "text-xs whitespace-nowrap",
                  c.kind === "measure" && "text-right"
                )}
              >
                {humanizeColumn(c.name)}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {result.rows.map((row, ri) => (
            <TableRow key={ri}>
              {result.columns.map((c, ci) => {
                const cell = row[ci]
                let rendered: string
                if (c.kind === "time")
                  rendered = formatBucket(
                    String(cell),
                    result.grain,
                    result.timezone
                  )
                else if (c.kind === "measure") {
                  const currency = rowCurrency(row, idx, fallback)
                  rendered = formatMeasure(cell, c.unit, currency, units)
                } else if (c.name === "psp" && cell)
                  rendered = pspKey(String(cell))
                else if (isProductDim(c.name) && cell)
                  rendered = productName(products, cell)
                else
                  rendered = cell === null || cell === "" ? "—" : String(cell)
                return (
                  <TableCell
                    key={c.name}
                    className={cn(
                      "text-xs",
                      c.kind === "measure" && "text-right tabular-nums"
                    )}
                  >
                    {rendered}
                  </TableCell>
                )
              })}
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  )
}

// CohortViz is a cohort heatmap: a row per cohort (the month its customers
// first had MRR), a column per month since, each cell the share of its
// customers still with MRR, or of its MRR, shaded by it. A query by basis
// offers both. One grid per product and currency.
function CohortViz({
  result,
  currency,
  products,
}: {
  result: MetricsResult
  currency?: string
  products?: ShownProduct[]
}) {
  const { text: adminText } = useAdminUI()
  const [basis, setBasis] = React.useState("subscribers")
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  if (!primary || cohortAt < 0 || monthAt < 0)
    return <Empty label={adminText("Group by cohort and months since start")} />
  const product = productDim(idx.dims)
  const grids = new Map<
    string,
    { product?: string; currency: string; rows: MetricsResult["rows"] }
  >()
  for (const row of result.rows) {
    if (basisAt >= 0 && row[basisAt] !== basis) continue
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    if (currency && c && c !== currency) continue
    const p = product ? String(row[product.index] ?? "") : undefined
    const key = JSON.stringify([p ?? null, c])
    const grid = grids.get(key) ?? { product: p, currency: c, rows: [] }
    grid.rows.push(row)
    grids.set(key, grid)
  }
  const currencies = new Set([...grids.values()].map((g) => g.currency))
  const several = new Set([...grids.values()].map((g) => g.product)).size > 1
  const drawn = productOrder([...grids.values()], (g) => g.product, products)
  return (
    <div className="flex h-full flex-col gap-2">
      {basisAt >= 0 ? (
        <Tabs value={basis} onValueChange={(v) => setBasis(String(v))}>
          <TabsList className="h-7">
            <TabsTrigger value="subscribers" className="px-2 text-xs">
              <AdminMessage id={"Customers"} />
            </TabsTrigger>
            <TabsTrigger value="mrr" className="px-2 text-xs">
              MRR
            </TabsTrigger>
          </TabsList>
        </Tabs>
      ) : null}
      {drawn.length === 0 ? (
        <Empty label={adminText("no data in range")} />
      ) : (
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-auto">
          {drawn.map((grid) => (
            <CohortGrid
              key={JSON.stringify([grid.product ?? null, grid.currency])}
              label={[
                several && grid.product !== undefined
                  ? productName(products, grid.product)
                  : "",
                currencies.size > 1 ? grid.currency : "",
              ]
                .filter(Boolean)
                .join(" · ")}
              product={grid.product}
              rows={grid.rows}
              cohortAt={cohortAt}
              monthAt={monthAt}
              valueAt={primary.index}
              unit={primary.unit}
            />
          ))}
        </div>
      )}
    </div>
  )
}

function CohortGrid({
  label,
  product,
  rows,
  cohortAt,
  monthAt,
  valueAt,
  unit,
}: {
  // label names the grid among several: its product, its currency.
  label: string
  product?: string
  rows: MetricsResult["rows"]
  cohortAt: number
  monthAt: number
  valueAt: number
  unit?: string
}) {
  const { text: adminText } = useAdminUI()
  const cohorts = [...new Set(rows.map((r) => String(r[cohortAt])))].sort()
  const span = Math.max(...rows.map((r) => Number(r[monthAt] ?? 0)), 0) + 1
  const cell = new Map(
    rows.map((r) => [`${r[cohortAt]}:${r[monthAt]}`, r[valueAt]])
  )
  return (
    <section className="min-w-0" data-product={product}>
      {label ? (
        <div className="mb-1 text-xs font-medium text-muted-foreground">
          {label}
        </div>
      ) : null}
      <div className="overflow-x-auto">
        <table className="w-full border-separate border-spacing-0.5 text-[0.6875rem] tabular-nums">
          <thead>
            <tr>
              <th className="sticky left-0 z-10 bg-card pr-2 text-left font-medium whitespace-nowrap text-muted-foreground">
                <AdminMessage id={"Cohort"} />
              </th>
              {Array.from({ length: span }, (_, n) => (
                <th
                  key={n}
                  className="min-w-10 text-center font-medium text-muted-foreground"
                >
                  {n === 0 ? adminText("Month 0") : `+${n}`}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {cohorts.map((cohort) => (
              <tr key={cohort}>
                <th className="sticky left-0 z-10 bg-card pr-2 text-left font-medium whitespace-nowrap">
                  {formatBucket(`${cohort}-01T12:00:00Z`, "month")}
                </th>
                {Array.from({ length: span }, (_, n) => {
                  const v = cell.get(`${cohort}:${n}`)
                  if (v === undefined || v === null) return <td key={n} />
                  // The shade deepens with the share kept; past the middle
                  // the text takes the page's background to stay legible in
                  // either theme. MRR kept can pass 100%.
                  const shade = Math.round(
                    Math.max(0, Math.min(1, Number(v))) * 85
                  )
                  return (
                    <td
                      key={n}
                      title={formatMeasure(v, unit)}
                      className="rounded-sm px-1 py-1 text-center"
                      style={{
                        background: `color-mix(in oklch, var(--chart-1) ${shade}%, var(--muted))`,
                        color:
                          shade > 45
                            ? "var(--background)"
                            : "var(--foreground)",
                      }}
                    >
                      {unit === "ratio"
                        ? `${Math.round(Number(v) * 100)}%`
                        : formatMeasure(v, unit)}
                    </td>
                  )
                })}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  )
}

// MatrixViz is a measure by two dimensions: a row per value of the first, a
// column per value of the second, each cell its first measure shaded by it
// (a ratio by its share, anything else against the largest) and the other
// measures in its title. A pair with no row is empty.
function MatrixViz({
  result,
  currency,
}: {
  result: MetricsResult
  currency?: string
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const [rowDim, colDim] = idx.dims.filter((d) => d.name !== "currency")
  const primary = idx.measures[0]
  if (!primary || !rowDim || !colDim)
    return <Empty label={adminText("Group by two dimensions")} />
  if (result.rows.length === 0)
    return <Empty label={adminText("No data in range")} />
  const label = (r: MetricsResult["rows"][number], at: number) =>
    String(r[at] ?? "")
  const rows = [...new Set(result.rows.map((r) => label(r, rowDim.index)))]
  const cols = [...new Set(result.rows.map((r) => label(r, colDim.index)))]
  rows.sort()
  cols.sort()
  const cells = new Map(
    result.rows.map((r) => [
      `${label(r, rowDim.index)}\u0000${label(r, colDim.index)}`,
      r,
    ])
  )
  const top = Math.max(
    ...result.rows.map((r) => Math.abs(Number(r[primary.index] ?? 0))),
    0
  )
  const format = (
    r: MetricsResult["rows"][number],
    m: { index: number; unit?: string }
  ) => formatMeasure(r[m.index], m.unit, rowCurrency(r, idx, currency), units)
  return (
    <div className="h-full overflow-auto">
      <table className="w-full border-separate border-spacing-0.5 text-[0.6875rem] tabular-nums">
        <thead className="sticky top-0 z-10 bg-card">
          <tr>
            <th className="sticky left-0 z-20 bg-card pr-2 text-left font-medium whitespace-nowrap text-muted-foreground">
              {humanizeColumn(rowDim.name)} → {humanizeColumn(colDim.name)}
            </th>
            {cols.map((c) => (
              <th
                key={c}
                className="min-w-14 bg-card px-1 text-center font-medium whitespace-nowrap text-muted-foreground"
              >
                {dimValueLabel(colDim.name, c)}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r}>
              <th className="sticky left-0 z-10 bg-card pr-2 text-left font-medium whitespace-nowrap">
                {dimValueLabel(rowDim.name, r)}
              </th>
              {cols.map((c) => {
                const row = cells.get(`${r}\u0000${c}`)
                const v = row ? row[primary.index] : null
                if (!row || v === null || v === undefined)
                  return <td key={c} data-matrix-cell={`${r} ${c}`} />
                const share =
                  primary.unit === "ratio"
                    ? Number(v)
                    : top > 0
                      ? Math.abs(Number(v)) / top
                      : 0
                // The shade deepens with the value; past the middle the text
                // takes the page's background to stay legible in either theme.
                const shade = Math.round(Math.max(0, Math.min(1, share)) * 85)
                return (
                  <td
                    key={c}
                    data-matrix-cell={`${r} ${c}`}
                    title={idx.measures
                      .map((m) => `${measureLabel(m.name)}: ${format(row, m)}`)
                      .join("\n")}
                    className="rounded-sm px-1 py-1 text-center"
                    style={{
                      background: `color-mix(in oklch, var(--chart-1) ${shade}%, var(--muted))`,
                      color:
                        shade > 45 ? "var(--background)" : "var(--foreground)",
                    }}
                  >
                    {format(row, primary)}
                  </td>
                )
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
