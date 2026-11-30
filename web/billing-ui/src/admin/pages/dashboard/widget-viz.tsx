import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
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
} from "#orck/admin/components/ui/table"
import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "#orck/admin/components/ui/chart"
import type {
  MetricsResult,
  MetricsThreshold,
  QueryMetricsParams,
  WidgetViz as VizType,
} from "#orck/admin/lib/api/metrics"
import type { ListPage, PSP } from "#orck/client/generated/wire"
import { cn } from "#orck/admin/lib/utils"
import { Tabs, TabsList, TabsTrigger } from "#orck/admin/components/ui/tabs"
import { useAdminServices } from "#orck/admin/context"
import { useMerchantConfig } from "#orck/admin/lib/capabilities"

import {
  changeOf,
  changeLine,
  collectedRevenue,
  dimValueLabel,
  donutSlices,
  type DonutSlice,
  chartColor,
  exactKey,
  filteredCurrency,
  groupSeries,
  moved,
  undatedText,
  type Undated,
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
import { MerchantUnitsContext, useDeclaredUnits, useUnits } from "./units"
import type { RangeWords } from "./range"

export function WidgetVizView({
  viz,
  result,
  query,
  spark,
  collected,
  words,
  undated,
  label,
  registry = emptyRegistry(),
}: {
  viz: VizType
  result: MetricsResult
  query?: QueryMetricsParams
  // spark is a kpi's query by time.
  spark?: MetricsResult
  // words say the page's range and its comparison.
  words?: RangeWords
  // undated is a forecast's renewals no one has dated.
  undated?: Undated | null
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
        undated={undated}
        label={label}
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
  undated,
  label,
  registry,
}: {
  viz: VizType
  result: MetricsResult
  query?: QueryMetricsParams
  spark?: MetricsResult
  collected?: MetricsResult
  words?: RangeWords
  undated?: Undated | null
  label?: string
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
          undated={undated}
          registry={registry}
        />
      )
    case "breakdown":
      return <BreakdownViz result={result} />
    case "stat":
      return (
        <StatViz
          result={result}
          currency={currency}
          words={words}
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
          registry={registry}
        />
      )
    case "donut":
      return <DonutViz result={result} currency={currency} />
    case "table":
      return <TableViz result={result} currency={currency} />
    case "cohort":
      return <CohortViz result={result} currency={currency} />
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
// from what, when, coloured by the measure's direction.
function Change({
  change,
  unit,
  currency,
  good,
  when,
}: {
  change: StatChange
  unit?: string
  currency?: string
  good: boolean | null
  when: string
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const shown = moved(change, unit)
  const text = changeLine(change, unit, currency, units)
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
      title={`${text} ${when}`}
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
  registry,
}: {
  result: MetricsResult
  spark?: MetricsResult
  currency?: string
  words?: RangeWords
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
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
  if (!primary) return <Empty label={adminText("no measure")} />
  const row = result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const value =
    !row &&
    ((primary.unit === "money" && !currency) || primary.unit === "ratio")
      ? "—"
      : formatMeasure(
          row ? row[primary.index] : 0,
          primary.unit,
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
  const series = line?.series.find(
    (s) =>
      s.measure === primary.name &&
      (!currency || !s.currency || s.currency === currency)
  )
  return (
    <div className="flex h-full flex-col justify-between gap-1">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
        <span
          className={cn(
            "text-2xl font-semibold tabular-nums @min-[12rem]/tile:text-3xl",
            tone
          )}
        >
          {value}
        </span>
        {result.rows.length > 1 ? (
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
      {line && series && line.data.length > 1 ? (
        <Sparkline data={line.data} dataKey={series.key} thresholds={levels} />
      ) : null}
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
  undated,
  registry,
}: {
  result: MetricsResult
  collected?: MetricsResult
  currency?: string
  words?: RangeWords
  undated?: Undated | null
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const figure = idx.measures[0]
  if (!figure) return <Empty label={adminText("no measure")} />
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
      {undated ? (
        <span
          className="truncate text-xs text-muted-foreground"
          title={undatedText(
            undated,
            formatMeasure(undated.mrr, "money", currency, units),
            adminText
          )}
          data-undated
        >
          {adminText("Includes")}{" "}
          {formatMeasure(undated.estimated, "money", currency, units)}{" "}
          {adminText("estimated from MRR: no confirmed date")}
        </span>
      ) : null}
    </div>
  )
}

// BreakdownViz is a count's total; its count at each value of its one
// dimension is in the tile's info.
function BreakdownViz({ result }: { result: MetricsResult }) {
  const { text: adminText } = useAdminUI()
  const idx = indexColumns(result.columns)
  const measure = idx.measures[0]
  if (!measure) return <Empty label={adminText("no measure")} />
  const total = result.rows.reduce(
    (sum, row) => sum + Number(row[measure.index] ?? 0),
    0
  )
  return (
    <Headline
      value={result.rows.length ? formatMeasure(total, measure.unit) : "—"}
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
  dataKey,
  thresholds = [],
}: {
  data: Record<string, number | string | null>[]
  dataKey: string
  thresholds?: MetricsThreshold[]
}) {
  const [entering, entered] = useEntrance()
  const config: ChartConfig = { [dataKey]: { color: chartColor(0) } }
  return (
    <ChartContainer
      config={config}
      className="pointer-events-none aspect-auto h-10 w-full"
      aria-hidden
      data-sparkline
    >
      <LineChart data={data} margin={{ left: 0, right: 0, top: 2, bottom: 2 }}>
        <YAxis hide domain={[0, "auto"]} />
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
        <Line
          dataKey={dataKey}
          type="monotone"
          stroke={chartColor(0)}
          strokeWidth={1.5}
          dot={false}
          activeDot={false}
          connectNulls
          isAnimationActive={entering}
          onAnimationEnd={entered}
        />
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
  registry,
}: {
  result: MetricsResult
  currency?: string
  words?: RangeWords
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()

  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label={adminText("no measure")} />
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
                .map((d) => String(row[d.index] ?? ""))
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
  const measure = series[0]
  return (
    <ChartTooltipContent
      {...props}
      formatter={(value, name, item) => {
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
              {seriesLabel(series.find((item) => item.key === String(name))) ??
                name}
            </span>
            <span className="font-mono font-medium tabular-nums">
              {formatMeasure(cell, measure.unit, measure.currency, units)}
            </span>
          </div>
        )
      }}
    />
  )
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
  registry,
}: {
  viz: "line" | "area" | "bar"
  result: MetricsResult
  currency?: string
  // label names a one-series chart's values.
  label?: string
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()

  const drawn = useDrawn(result)
  const { data, series } = React.useMemo(() => {
    const pivoted = pivotTimeSeries(drawn, currency)
    return label && pivoted.series.length === 1
      ? { ...pivoted, series: [{ ...pivoted.series[0], label }] }
      : pivoted
  }, [drawn, currency, label])
  const groups = React.useMemo(() => groupSeries(series), [series])
  if (data.length === 0 || series.length === 0)
    return <Empty label={adminText("no data in range")} />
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
        <section key={group.key} className="min-h-44 shrink-0">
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
  const [entering, entered] = useEntrance()
  const config: ChartConfig = {}
  const color = (s: PivotSeries, i: number) => s.color ?? chartColor(i)
  series.forEach((s, i) => {
    config[s.key] = { label: seriesLabel(s), color: color(s, i) }
  })
  const unit = series[0]?.unit
  const tickFormatter = (v: number) =>
    formatMeasure(v, unit, series[0]?.currency, units)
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
  const chartProps = { data, margin: { left: 4, right: 4, top: 4, bottom: 0 } }
  const first = incompleteFrom
    ? data.findLastIndex((row) => String(row.bucketISO) <= incompleteFrom)
    : -1
  const hatch =
    incompleteFrom && data.length > 0 ? (
      <>
        <defs>
          <pattern
            id="incomplete-hatch"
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
          fill="url(#incomplete-hatch)"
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
  // line per measure whose series go both ways.
  const nets =
    viz === "bar"
      ? [...new Set(series.map((s) => s.measure))].flatMap((measure) => {
          const parts = series.filter((s) => s.measure === measure)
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
                  key: `net:${measure}`,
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
          for (const n of nets)
            out[n.key] = n.parts.reduce(
              (sum, s) => sum + Number(row[s.key] ?? 0),
              0
            )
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
  const legend =
    series.length > 1 ? (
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
              stackId={s.measure}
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
              stackId={s.measure}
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

function DonutViz({
  result,
  currency,
}: {
  result: MetricsResult
  currency?: string
}) {
  const { text: adminText } = useAdminUI()

  const { columns, rows } = result
  const idx = indexColumns(columns)
  const primary = idx.measures[0]
  const pspKey = usePSPKeys(idx.dims.some((d) => d.name === "psp"))
  const groups = React.useMemo(
    () => groupSeries(donutSlices({ columns, rows }, currency, pspKey)),
    [columns, rows, currency, pspKey]
  )
  if (!primary) return <Empty label={adminText("no measure")} />
  if (groups.length === 0)
    return <Empty label={adminText("no data in range")} />
  return (
    <div className="flex h-full flex-col gap-4 overflow-auto">
      {groups.map((group) => (
        <DonutChart
          key={group.key}
          label={group.label}
          slices={group.series}
          several={groups.length > 1}
        />
      ))}
    </div>
  )
}

const DonutChart = React.memo(function DonutChart({
  label,
  slices,
  several,
}: {
  label: string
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
    <section className={several ? "min-h-44 shrink-0" : "h-full"}>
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
    return <Empty label={adminText("no data in range")} />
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
}: {
  result: MetricsResult
  currency?: string
}) {
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  // A PSP reads as its key, for those who may read the PSPs.
  const pspKey = usePSPKeys(result.columns.some((c) => c.name === "psp"))

  const idx = indexColumns(result.columns)
  if (result.rows.length === 0)
    return <Empty label={adminText("no data in range")} />
  return (
    <div className="h-full overflow-auto">
      <Table>
        <TableHeader>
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
// offers both. One grid per currency.
function CohortViz({
  result,
  currency,
}: {
  result: MetricsResult
  currency?: string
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
    return <Empty label={adminText("group by cohort and months since start")} />
  const byCurrency = new Map<string, MetricsResult["rows"]>()
  for (const row of result.rows) {
    if (basisAt >= 0 && row[basisAt] !== basis) continue
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    if (currency && c && c !== currency) continue
    byCurrency.set(c, [...(byCurrency.get(c) ?? []), row])
  }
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
      {byCurrency.size === 0 ? (
        <Empty label={adminText("no data in range")} />
      ) : (
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-auto">
          {[...byCurrency].map(([c, rows]) => (
            <CohortGrid
              key={c}
              currency={byCurrency.size > 1 ? c : undefined}
              rows={rows}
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
  currency,
  rows,
  cohortAt,
  monthAt,
  valueAt,
  unit,
}: {
  currency?: string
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
    <section className="min-w-0">
      {currency ? (
        <div className="mb-1 text-xs font-medium text-muted-foreground">
          {currency}
        </div>
      ) : null}
      <div className="overflow-x-auto">
        <table className="w-full border-separate border-spacing-0.5 text-[0.6875rem] tabular-nums">
          <thead>
            <tr>
              <th className="pr-2 text-left font-medium whitespace-nowrap text-muted-foreground">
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
                <th className="pr-2 text-left font-medium whitespace-nowrap">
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
    return <Empty label={adminText("group by two dimensions")} />
  if (result.rows.length === 0)
    return <Empty label={adminText("no data in range")} />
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
        <thead>
          <tr>
            <th className="pr-2 text-left font-medium whitespace-nowrap text-muted-foreground">
              {humanizeColumn(rowDim.name)} → {humanizeColumn(colDim.name)}
            </th>
            {cols.map((c) => (
              <th
                key={c}
                className="min-w-14 px-1 text-center font-medium whitespace-nowrap text-muted-foreground"
              >
                {dimValueLabel(colDim.name, c)}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r}>
              <th className="pr-2 text-left font-medium whitespace-nowrap">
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
