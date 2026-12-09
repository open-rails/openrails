// Single-figure and tile visualizations: KPI (headline + delta + sparkline +
// thresholds), Forecast (projected figure vs collected), and Stat (1-3 rows).
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowDown02Icon, ArrowUp02Icon } from "@hugeicons/core-free-icons"
import { Line, LineChart, ReferenceLine, YAxis } from "recharts"

import { ChartContainer } from "#orba/components/ui/chart"
import type { MetricsResult, MetricsThreshold } from "#orba/lib/api/metrics"
import { useAdminServices } from "#orba/context"
import { cn } from "#orba/lib/utils"

import { inForce, nearest, reached, severest } from "../levels"
import {
  changeAmount,
  changeLine,
  changeOf,
  chartColor,
  collectedRevenue,
  formatMeasure,
  indexColumns,
  isProductDim,
  moved,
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
  useEntrance,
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
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const shown = moved(change, unit)
  const direction = change.amount > 0 ? "up" : "down"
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
      data-change-direction={shown ? direction : "flat"}
    >
      {shown && (
        <HugeiconsIcon
          icon={change.amount > 0 ? ArrowUp02Icon : ArrowDown02Icon}
          strokeWidth={2}
          className="size-3.5 shrink-0"
          aria-label={adminText(change.amount > 0 ? "Up" : "Down")}
        />
      )}
      <span className="truncate">{text}</span>
    </span>
  )
}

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

const Sparkline = React.memo(function Sparkline({
  data,
  series,
  thresholds = [],
}: {
  data: Record<string, number | string | null>[]
  series: { key: string; color: string }[]
  thresholds?: MetricsThreshold[]
}) {
  const [entering, entered] = useEntrance()
  const config = buildChartConfig(series)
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
  const lines = React.useMemo(
    () => productLines(result, products),
    [result, products]
  )
  const split = !!lines && lines.length > 1
  const row = lines ? lines[0]?.rows[0] : result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const program = primary ? registry.measure(primary.name)?.program : undefined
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
  const value = figureValue(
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
  const tone = crossed
    ? crossed === severest(levels, direction)
      ? "text-failed"
      : "text-held"
    : undefined
  const ahead = nearest(levels, direction)
  return (
    <div className="flex h-full flex-col justify-between gap-1">
      <Headline
        value={value}
        tone={tone}
        more={!lines ? result.rows.length - 1 : 0}
      />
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
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label={adminText("No measure")} />
  const row = result.rows[0]
  const currency = row ? rowCurrency(row, idx, fallback) : fallback
  const cell = (name: string) => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  const value = cell(primary.name)
  const has = (name: string) => idx.measures.some((m) => m.name === name)
  const isNewSales = primary.name === "expected_new_sales"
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
  const when =
    compareWhen ?? `${adminText("collected")} ${words?.last ?? ""}`.trim()
  return (
    <div className="flex h-full flex-col gap-1">
      <Headline
        value={formatMeasure(value, primary.unit, currency, units)}
        more={result.rows.length - 1}
      />
      {change ? (
        <Change
          change={change}
          unit={primary.unit}
          currency={currency}
          good={better(registry, primary.name, change.amount)}
          when={when}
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
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return <Empty label={adminText("No measure")} />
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
          +{result.rows.length - 3}
          <AdminMessage id={" more"} />
        </span>
      ) : null}
    </div>
  )
}
