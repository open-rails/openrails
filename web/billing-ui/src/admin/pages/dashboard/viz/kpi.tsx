// Single-figure and tile visualizations: KPI (headline + delta + sparkline +
// thresholds), Forecast (projected figure vs collected), and Stat (1-3 rows).
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowDown02Icon, ArrowUp02Icon } from "@hugeicons/core-free-icons"
import { Line, LineChart, ReferenceLine, YAxis } from "recharts"

import { Badge } from "#orba/components/ui/badge"
import { ChartContainer } from "#orba/components/ui/chart"
import type { MetricsResult, MetricsThreshold } from "#orba/lib/api/metrics"
import { useAdminServices } from "#orba/context"
import { cn } from "#orba/lib/utils"

import {
  isAccumulatingFlowOnly,
  prepareSparklineData,
  sparklineDomain,
  tailKey,
  trailingIncomplete,
} from "../incomplete"
import { inForce, nearest, reached, severest } from "../levels"
import {
  isDisputeStandingUnmonitored,
  unmonitoredReason,
} from "../programs"
import {
  changeAmount,
  changeLine,
  changeOf,
  chartColor,
  collectedPausedReason,
  collectedRevenue,
  formatMeasure,
  indexColumns,
  isProductDim,
  moved,
  partialBoundKind,
  partialBoundLabel,
  partialBoundNote,
  partialExcludedPSPs,
  pivotTimeSeries,
  rowCurrency,
  statChange,
  type Pivoted,
  type StatChange,
} from "../lib"
import {
  productLines,
  productName,
  productOrder,
  type ProductLine,
  type ShownProduct,
} from "../products"
import type { RangeWords } from "../range"
import type { Registry } from "../registry"
import { useUnits } from "../units"
import {
  buildChartConfig,
  Empty,
  Headline,
  ProductList,
  useDrawn,
} from "./shared"

export function better(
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

function figureValue(
  row: MetricsResult["rows"][number] | undefined,
  measure: { index: number; unit?: string; class?: string },
  currency: string | undefined,
  units: ReturnType<typeof useUnits>
): string {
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

export function Change({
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
  const units = useUnits()
  const shown = moved(change, unit)
  const direction = change.amount > 0 ? "up" : "down"
  const line = changeLine(change, unit, currency, units)
  const text = compact ? changeAmount(change, unit, currency, units) : line
  return (
    <span
      className={cn(
        "flex shrink-0 items-center gap-1 text-xs leading-tight font-medium",
        !shown || good === null
          ? "text-muted-foreground"
          : good
            ? "text-settled"
            : "text-failed"
      )}
      title={`${line} ${when}`}
      data-change
      data-change-direction={shown ? direction : "flat"}
    >
      {shown && (
        <HugeiconsIcon
          icon={change.amount > 0 ? ArrowUp02Icon : ArrowDown02Icon}
          strokeWidth={2}
          className="size-3.5 shrink-0"
          aria-label={change.amount > 0 ? "Up" : "Down"}
        />
      )}
      <span className="truncate">{text}</span>
    </span>
  )
}

function useMonitorStanding(
  program: string | undefined,
  at: string,
  psp?: string
) {
  const { adminQueries } = useAdminServices()
  const { data } = useQuery({
    ...adminQueries.disputePrograms(at),
    enabled: Boolean(program),
    meta: undefined,
  })
  const order = ["warning", "excessive", "high_excessive"]
  const standings = (data?.data ?? []).filter(
    (s) => s.program === program && (!psp || s.psp_id === psp)
  )
  const level = standings
    .filter((s) => s.level !== "none")
    .map((s) => s.level)
    .sort((a, b) => order.indexOf(a) - order.indexOf(b))
    .at(-1)
  const unmonitoredList = standings.filter(isDisputeStandingUnmonitored)
  const unmonitored =
    !level && standings.length > 0 && unmonitoredList.length > 0
  const unmonitoredHint = unmonitored
    ? unmonitoredList.length === standings.length
      ? unmonitoredReason(unmonitoredList[0])
      : "Dispute feed off on some PSPs"
    : undefined
  return { level, unmonitored, unmonitoredHint }
}

function sparkLines(
  line: Pivoted | undefined,
  lines: ProductLine[] | null,
  measure: string | undefined,
  currency: string | undefined
): {
  series: { key: string; color: string }[]
  matchesPrimary: boolean
  measure?: string
} {
  if (!line || !measure || line.series.length === 0)
    return { series: [], matchesPrimary: false }
  const matchesPrimary = line.series.some((s) => s.measure === measure)
  const target = matchesPrimary ? measure : line.series[0]?.measure
  if (!target) return { series: [], matchesPrimary: false }
  if (lines && lines.length > 1)
    return {
      series: productOrder(
        line.series.filter((s) => s.measure === target),
        (s) => s.product,
        lines.map((l) => l.product)
      ).map((s) => ({
        key: s.key,
        color:
          lines.find((l) => l.product.id === s.product)?.product.color ??
          chartColor(0),
      })),
      matchesPrimary,
      measure: target,
    }
  const own =
    line.series.find(
      (s) =>
        s.measure === target &&
        (!currency || !s.currency || s.currency === currency)
    ) ?? line.series.find((s) => s.measure === target)
  return {
    series: own ? [{ key: own.key, color: chartColor(0) }] : [],
    matchesPrimary,
    measure: target,
  }
}

const EMPTY_THRESHOLDS: MetricsThreshold[] = []
const SPARKLINE_MARGIN = { left: 0, right: 0, top: 2, bottom: 2 }

const Sparkline = React.memo(function Sparkline({
  data,
  series,
  thresholds = EMPTY_THRESHOLDS,
  incompleteIndex = -1,
  holdLastComplete = false,
}: {
  data: Record<string, number | string | null>[]
  series: { key: string; color: string }[]
  thresholds?: MetricsThreshold[]
  incompleteIndex?: number
  holdLastComplete?: boolean
}) {
  const config = React.useMemo(() => buildChartConfig(series), [series])
  const prepared = React.useMemo(
    () =>
      prepareSparklineData(data, series, incompleteIndex, holdLastComplete),
    [data, series, incompleteIndex, holdLastComplete]
  )
  const domain = React.useMemo<[number, number] | [number, "auto"]>(() => {
    const keys = prepared.hasTail
      ? series.flatMap((s) => [s.key, tailKey(s.key)])
      : series.map((s) => s.key)
    return sparklineDomain(prepared.data, keys, thresholds.length > 0)
  }, [prepared, series, thresholds.length])
  return (
    <ChartContainer
      config={config}
      className="pointer-events-none aspect-auto h-8 min-h-5 w-full shrink"
      aria-hidden
      data-sparkline
      data-sparkline-incomplete={prepared.hasTail ? "true" : undefined}
    >
      <LineChart data={prepared.data} margin={SPARKLINE_MARGIN}>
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
            isAnimationActive={false}
          />
        ))}
        {prepared.hasTail
          ? series.map((s) => (
              <Line
                key={tailKey(s.key)}
                dataKey={tailKey(s.key)}
                type={holdLastComplete ? "linear" : "monotone"}
                stroke="var(--muted-foreground)"
                strokeOpacity={0.55}
                strokeWidth={1.5}
                strokeDasharray="3 3"
                dot={false}
                activeDot={false}
                connectNulls
                isAnimationActive={false}
              />
            ))
          : null}
      </LineChart>
    </ChartContainer>
  )
})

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
  const measureMeta = {
    ...measure,
    class: registry.measure(measure.name)?.class,
  }
  return (
    <ProductList
      items={lines.map(({ product, rows }) => {
        const row = rows[0]
        const currency = row ? rowCurrency(row, idx, fallback) : fallback
        const change = row ? statChange(result, row, measure.index) : null
        return {
          product,
          value: figureValue(row, measureMeta, currency, units),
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

export function KpiViz({
  result,
  spark,
  subtitle,
  currency: fallback,
  psp,
  filters,
  words,
  products,
  registry,
}: {
  result: MetricsResult
  spark?: MetricsResult
  subtitle?: string | null
  currency?: string
  psp?: string
  filters?: Record<string, string[]> | null
  words?: RangeWords
  products?: ShownProduct[]
  registry: Registry
}) {
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const lines = React.useMemo(
    () =>
      productLines({ columns: result.columns, rows: result.rows }, products),
    [result.columns, result.rows, products]
  )
  const split = !!lines && lines.length > 1
  const row = lines ? lines[0]?.rows[0] : result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const program = primary ? registry.measure(primary.name)?.program : undefined
  const last = Date.parse(result.range.to) - 1
  const end = new Date(last).toISOString()
  const {
    level: monitor,
    unmonitored,
    unmonitoredHint,
  } = useMonitorStanding(program, end, psp)
  const measure = result.columns.find((c) => c.kind === "measure")?.name
  const levels = React.useMemo(
    () => (measure ? inForce(registry.thresholds(measure), last) : []),
    [registry, measure, last]
  )
  const sparkDrawn = useDrawn(spark, psp)
  const line = React.useMemo(
    () => (sparkDrawn ? pivotTimeSeries(sparkDrawn, fallback) : undefined),
    [sparkDrawn, fallback]
  )
  const {
    series: sparkSeries,
    matchesPrimary: sparkMatchesPrimary,
    measure: sparkMeasure,
  } = React.useMemo(
    () => sparkLines(line, lines, primary?.name, currency),
    [line, lines, primary?.name, currency]
  )
  const sparkDropsPsp =
    Boolean(psp) &&
    registry.loaded &&
    Boolean(primary && registry.dims([primary.name]).includes("psp")) &&
    Boolean(sparkMeasure && !registry.dims([sparkMeasure]).includes("psp"))
  const drawn =
    !sparkDropsPsp && line && sparkSeries.length > 0 && line.data.length > 1
      ? line
      : null
  const sparkMeasures = React.useMemo(
    () => (sparkMeasure ? [sparkMeasure] : []),
    [sparkMeasure]
  )
  const sparkIncompleteIndex = React.useMemo(
    () =>
      drawn && sparkDrawn
        ? trailingIncomplete(drawn.data, {
            incompleteFrom: sparkDrawn.known_through,
            rangeEnd: sparkDrawn.range.to,
            grain: sparkDrawn.grain,
            timeZone: sparkDrawn.timezone,
            measures: sparkMeasures,
            registry,
          }).index
        : -1,
    [drawn, sparkDrawn, sparkMeasures, registry]
  )
  const sparkHoldLast = isAccumulatingFlowOnly(sparkMeasures, registry)
  if (!primary) return <Empty label="No measure" />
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
        {subtitle ? (
          <span
            className="shrink-0 truncate text-[0.6875rem] leading-tight text-muted-foreground tabular-nums"
            data-kpi-subtitle=""
            title={subtitle}
          >
            {subtitle}
          </span>
        ) : null}
        {drawn ? (
          <Sparkline
            data={drawn.data}
            series={sparkSeries}
            incompleteIndex={sparkIncompleteIndex}
            holdLastComplete={sparkHoldLast}
          />
        ) : null}
      </div>
    )
  const value = figureValue(
    row,
    { ...primary, class: registry.measure(primary.name)?.class },
    currency,
    units
  )
  const partialExcluded = partialExcludedPSPs(result, psp)
  const hasReading = Boolean(row && row[primary.index] !== null && !unmonitored)
  const boundKind =
    hasReading && partialExcluded.length > 0
      ? partialBoundKind(primary.name, primary.unit, filters)
      : null
  const displayValue = unmonitored
    ? "—"
    : boundKind === "lower_bound"
      ? `≥ ${value}`
      : value
  const change = row ? statChange(result, row, primary.index) : null
  const direction = registry.direction(primary.name)
  const reading = row ? Number(row[primary.index] ?? NaN) : NaN
  const hasNumericReading = hasReading && Number.isFinite(reading)
  const passed = hasNumericReading ? reached(levels, reading, direction) : null
  const crossed = !hasNumericReading
    ? undefined
    : program
      ? levels.find((l) => l.label === monitor?.replaceAll("_", " "))
      : passed
  const tone = crossed
    ? crossed === severest(levels, direction)
      ? "text-failed"
      : "text-held"
    : undefined
  const ahead = nearest(levels, direction)
  return (
    <div className="flex h-full flex-col justify-between gap-0.5">
      <Headline
        value={displayValue}
        tone={unmonitored ? undefined : tone}
        more={!lines ? result.rows.length - 1 : 0}
      />
      {subtitle && !unmonitored ? (
        <span
          className="shrink-0 truncate text-[0.6875rem] leading-tight text-muted-foreground tabular-nums"
          data-kpi-subtitle=""
          title={subtitle}
        >
          {subtitle}
        </span>
      ) : null}
      {boundKind ? (
        <span
          className="shrink-0 truncate text-[0.6875rem] leading-tight text-muted-foreground"
          data-partial-bound={boundKind}
          title={partialBoundNote(partialExcluded, boundKind, primary.unit)}
        >
          {partialBoundLabel(partialExcluded, boundKind)}
        </span>
      ) : null}
      {change !== null && !unmonitored ? (
        <Change
          change={change}
          unit={primary.unit}
          currency={currency}
          good={better(registry, primary.name, change.amount)}
          when={whenOf(registry, primary.name, words)}
        />
      ) : null}
      {unmonitored ? (
        <div
          className="flex min-w-0 shrink-0 flex-wrap items-center gap-1.5"
          data-dispute-unmonitored="true"
          title={unmonitoredHint}
        >
          <Badge
            variant="outline"
            className="h-4 shrink-0 border-amber-500/40 bg-amber-500/10 px-1.5 text-[0.625rem] text-amber-700 dark:text-amber-400"
          >
            Unmonitored
          </Badge>
          {unmonitoredHint ? (
            <span className="line-clamp-2 text-[0.6875rem] leading-snug text-muted-foreground">
              {unmonitoredHint}
            </span>
          ) : null}
        </div>
      ) : levels.length > 0 && hasNumericReading ? (
        <span
          className={cn(
            "shrink-0 truncate text-[0.6875rem] leading-tight tabular-nums",
            crossed ? cn("font-medium", tone) : "text-muted-foreground"
          )}
          title={`Levels in force at the range's end: ${levels
            .map((t) => `${t.label} ${formatMeasure(t.value, primary.unit)}`)
            .join(" · ")}`}
        >
          {crossed ? (
            <>
              Reached {crossed.label}{" "}
              {formatMeasure(crossed.value, primary.unit)}
            </>
          ) : passed ? (
            <>
              Past {passed.label} {formatMeasure(passed.value, primary.unit)};
              minimums not met
            </>
          ) : (
            <>
              {direction === "up_is_good" ? "Above " : "Below "}
              {ahead!.label} {formatMeasure(ahead!.value, primary.unit)}
            </>
          )}
        </span>
      ) : null}
      {drawn && !unmonitored ? (
        <Sparkline
          data={drawn.data}
          series={sparkSeries}
          thresholds={sparkMatchesPrimary ? levels : EMPTY_THRESHOLDS}
          incompleteIndex={sparkIncompleteIndex}
          holdLastComplete={sparkHoldLast}
        />
      ) : null}
    </div>
  )
}

export function ForecastViz({
  result,
  collected,
  compareWhen,
  currency: fallback,
  psp,
  words,
  registry,
}: {
  result: MetricsResult
  collected?: MetricsResult
  compareWhen?: string | null
  currency?: string
  psp?: string
  words?: RangeWords
  registry: Registry
}) {
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label="No measure" />
  const row = result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const cell = (name: string) => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  const value = cell(primary.name)
  const has = (name: string) => idx.measures.some((m) => m.name === name)
  const isNewSales =
    primary.name === "expected_new_sales" ||
    primary.name === "expected_new_sales_count"
  const needs = !row
    ? isNewSales
      ? "Needs new-sales history"
      : "Nothing due"
    : value !== null
      ? null
      : isNewSales
        ? "Needs new-sales history"
        : has("expected_cancel_rate") && cell("expected_cancel_rate") === null
          ? "Needs subscriber history"
          : "Needs renewal history"
  const change =
    compareWhen !== null && value !== null && collected
      ? changeOf(value, collectedRevenue(collected, psp))
      : null
  const comparePaused =
    !change && compareWhen !== null && value !== null && collected
      ? collectedPausedReason(collected, psp)
      : null
  const when = compareWhen ?? `collected ${words?.last ?? ""}`.trim()
  const partialOwn = partialExcludedPSPs(result, psp)
  const partialExcluded =
    partialOwn.length > 0 ? partialOwn : partialExcludedPSPs(collected, psp)
  const boundKind =
    value !== null && partialExcluded.length > 0
      ? partialBoundKind(primary.name, primary.unit)
      : null
  const formattedValue = formatMeasure(value, primary.unit, currency, units)
  const displayValue =
    boundKind === "lower_bound" ? `≥ ${formattedValue}` : formattedValue
  return (
    <div className="flex h-full flex-col gap-1">
      <Headline value={displayValue} more={result.rows.length - 1} />
      {boundKind ? (
        <span
          className="shrink-0 truncate text-[0.6875rem] leading-tight text-muted-foreground"
          data-partial-bound={boundKind}
          title={partialBoundNote(partialExcluded, boundKind, primary.unit)}
        >
          {partialBoundLabel(partialExcluded, boundKind)}
        </span>
      ) : null}
      {change ? (
        <Change
          change={change}
          unit={primary.unit}
          currency={currency}
          good={better(registry, primary.name, change.amount)}
          when={when}
        />
      ) : comparePaused ? (
        <span
          className="shrink-0 text-xs text-muted-foreground"
          data-forecast-compare-paused
        >
          {comparePaused}
        </span>
      ) : null}
      {needs ? (
        <span
          className="shrink-0 text-xs text-muted-foreground"
          data-unknown-reason
        >
          {needs}
        </span>
      ) : null}
    </div>
  )
}

export function StatViz({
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
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label="No measure" />
  if (result.rows.length === 0) {
    return (
      <div className="text-2xl font-semibold tabular-nums @min-[12rem]/tile:text-3xl">
        {figureValue(
          undefined,
          { ...primary, class: registry.measure(primary.name)?.class },
          fallback,
          units
        )}
      </div>
    )
  }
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
                .join(" · ")
            : ""
        return (
          <div
            key={i}
            className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5"
          >
            <span
              className={cn(
                "font-semibold tabular-nums",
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
          +{result.rows.length - 3} more
        </span>
      ) : null}
    </div>
  )
}
