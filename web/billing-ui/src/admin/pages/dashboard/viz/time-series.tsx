// Time-series chart primitive: line, area (signed stacked), and bar (signed
// stacked with net overlay line), with threshold bands and incomplete-data hatching.
import { useAdminUI } from "#orba/ui-context"
import * as React from "react"
import {
  Area,
  AreaChart,
  Bar,
  CartesianGrid,
  ComposedChart,
  LabelList,
  Line,
  ReferenceArea,
  ReferenceLine,
  XAxis,
  YAxis,
} from "recharts"

import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
} from "#orba/components/ui/chart"
import type { MetricsResult } from "#orba/lib/api/metrics"
import { addDecimals } from "#orba/lib/format"

import { band, inForce, severest } from "../levels"
import {
  exactKey,
  pivotTimeSeries,
  type Pivoted,
  type PivotSeries,
} from "../lib"
import type { ShownProduct } from "../products"
import { measureLabel, type Registry } from "../registry"
import { useUnits } from "../units"
import {
  buildChartConfig,
  Empty,
  formatAxisTick,
  MetricTooltip,
  orderSeriesGroups,
  perProductSplit,
  productSeries,
  rateAxisTop,
  seriesColor,
  seriesLabel,
  unnamed,
  useDimLabel,
  useDrawn,
  useEntrance,
} from "./shared"

type NetSeries = PivotSeries & { parts: PivotSeries[] }

// Shared fill opacity for stacked area bands, legend swatches, and tooltip
// swatches so every band (including Unknown grey) visually matches its key in
// both light and dark modes.
export const AREA_FILL_OPACITY = 0.55

// firstStaleBucketIndex returns the index of the first bucket whose interval
// [bucketStart, bucketEnd) extends past incompleteFrom (using numeric epoch ms
// so fractional-second timestamps compare accurately), or -1 when none does.
export function firstStaleBucketIndex(
  data: Pivoted["data"],
  incompleteFrom?: string | null,
  rangeEnd?: string
): number {
  if (!incompleteFrom || data.length === 0) return -1
  const incompleteMs = Date.parse(incompleteFrom)
  if (!Number.isFinite(incompleteMs)) return -1
  const endFallback = rangeEnd ? Date.parse(rangeEnd) : NaN
  for (let i = 0; i < data.length; i++) {
    const startMs = Date.parse(String(data[i].bucketISO ?? ""))
    if (!Number.isFinite(startMs)) continue
    if (startMs >= incompleteMs) return i
    const nextISO = data[i + 1]?.bucketISO
    const endMs = nextISO ? Date.parse(String(nextISO)) : endFallback
    if (Number.isFinite(endMs) && endMs > incompleteMs) return i
  }
  return -1
}

function buildThresholds(
  data: Pivoted["data"],
  series: PivotSeries[],
  registry: Registry,
  rangeEnd?: string
) {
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
  const nodes = levelled.flatMap((l) => {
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
  return { hasLevels: levelled.length > 0, top, plotted, nodes }
}

const stackOf = (s: PivotSeries) => s.stack ?? s.measure

function buildSignedNets(
  data: Pivoted["data"],
  series: PivotSeries[]
): { nets: NetSeries[]; data: Pivoted["data"] } {
  const nets: NetSeries[] = [...new Set(series.map(stackOf))].flatMap(
    (stack) => {
      const parts = series.filter((s) => stackOf(s) === stack)
      const signed =
        parts.length > 1 &&
        data.some((row) => parts.some((s) => Number(row[s.key] ?? 0) < 0)) &&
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
    }
  )
  if (!nets.length) return { nets, data }
  const enriched = data.map((row) => {
    const out = { ...row }
    for (const n of nets) {
      out[n.key] = n.parts.reduce((sum, s) => sum + Number(row[s.key] ?? 0), 0)
      if (n.unit === "money") {
        let exactSum: string | null = "0"
        for (const s of n.parts) {
          const raw = row[exactKey(s.key)]
          if (typeof raw === "string") {
            exactSum = exactSum !== null ? addDecimals(exactSum, raw) : null
          } else if (raw !== 0) {
            exactSum = null
          }
        }
        if (exactSum !== null) out[exactKey(n.key)] = exactSum
      }
    }
    return out
  })
  return { nets, data: enriched }
}

export function TimeSeriesViz({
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
  label?: string
  products?: ShownProduct[]
  registry: Registry
}) {
  const { text: adminText } = useAdminUI()
  const drawn = useDrawn(result)
  const dimLabel = useDimLabel(products)
  const { data, series, apart } = React.useMemo(() => {
    const split = perProductSplit(drawn.columns, registry)
    const pivoted = pivotTimeSeries(
      drawn,
      currency,
      split === "apart" ? unnamed(dimLabel) : dimLabel
    )
    const styled = productSeries(pivoted.series, split, products)
    return {
      data: pivoted.data,
      series: label && styled.length === 1 ? [{ ...styled[0], label }] : styled,
      apart: split === "apart",
    }
  }, [drawn, currency, dimLabel, registry, products, label])
  const groups = React.useMemo(
    () => orderSeriesGroups(series, apart, products),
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
        timeZone={drawn.timezone}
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
              timeZone={drawn.timezone}
            />
          </div>
        </section>
      ))}
    </div>
  )
}

const TimeSeriesChart = React.memo(function TimeSeriesChart({
  viz,
  data,
  series,
  registry,
  rangeEnd,
  incompleteFrom,
  timeZone,
}: Pivoted & {
  viz: "line" | "area" | "bar"
  registry: Registry
  rangeEnd?: string
  incompleteFrom?: string | null
  timeZone?: string
}) {
  const units = useUnits()
  const hatchId = `incomplete-hatch-${React.useId().replace(/[^a-zA-Z0-9_-]/g, "")}`
  const [entering, entered] = useEntrance()
  const config = buildChartConfig(
    series.map((s, i) => ({
      key: s.key,
      label: seriesLabel(s),
      color: seriesColor(s, i),
    }))
  )
  const unit = series[0]?.unit
  const tickFormatter = (v: number) =>
    formatAxisTick(v, unit, series[0]?.currency, units)

  const thresholds = buildThresholds(data, series, registry, rangeEnd)
  const { nets, data: barData } =
    viz === "bar" ? buildSignedNets(data, series) : { nets: [], data }
  for (const n of nets)
    config[n.key] = { label: n.label, color: "var(--foreground)" }

  const chartProps = {
    data,
    margin: {
      left: 4,
      right: 4,
      top: thresholds.hasLevels ? 16 : 4,
      bottom: 0,
    },
  }
  const firstStale = firstStaleBucketIndex(data, incompleteFrom, rangeEnd)
  const staleBucketFromMs =
    firstStale >= 0
      ? Date.parse(String(data[firstStale].bucketISO ?? ""))
      : null
  const singleFinalBucket =
    firstStale >= 0 && firstStale === data.length - 1 && viz !== "bar"
  const hatch =
    firstStale >= 0 && data.length > 0 ? (
      singleFinalBucket ? (
        <ReferenceLine
          x={data[firstStale].bucket as string}
          stroke="var(--muted-foreground)"
          strokeOpacity={0.65}
          strokeDasharray="3 3"
          ifOverflow="extendDomain"
        />
      ) : (
        <>
          <defs>
            <pattern
              id={hatchId}
              width="6"
              height="6"
              patternUnits="userSpaceOnUse"
              patternTransform="rotate(45)"
            >
              <rect
                width="6"
                height="6"
                fill="var(--muted-foreground)"
                fillOpacity={0.12}
              />
              <line
                x1="0"
                y1="0"
                x2="0"
                y2="6"
                stroke="var(--muted-foreground)"
                strokeOpacity={0.28}
              />
            </pattern>
          </defs>
          <ReferenceArea
            x1={data[firstStale].bucket as string}
            x2={data[data.length - 1].bucket as string}
            fill={`url(#${hatchId})`}
            fillOpacity={1}
            stroke="var(--muted-foreground)"
            strokeOpacity={0.35}
            strokeDasharray="3 3"
            ifOverflow="extendDomain"
          />
        </>
      )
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
        allowDecimals={unit === "money" || unit === "ratio" || unit === "days"}
        domain={
          unit === "ratio"
            ? thresholds.hasLevels
              ? [0, thresholds.top]
              : [0, (max: number) => (max > 0 ? rateAxisTop(max) : 1)]
            : undefined
        }
      />
    </>
  )
  const areaSwatchOpacity = viz === "area" ? AREA_FILL_OPACITY : undefined
  const tooltip = (
    <ChartTooltip
      content={
        <MetricTooltip
          series={nets.length ? [...series, ...nets] : series}
          swatchFillOpacity={areaSwatchOpacity}
          incompleteFrom={incompleteFrom}
          staleBucketFromMs={staleBucketFromMs}
          timeZone={timeZone}
        />
      }
    />
  )
  const legend =
    series.length > 1 || series.some((s) => s.dimensions.length > 0) ? (
      <ChartLegend
        content={
          <ChartLegendContent
            className="flex-wrap gap-x-4 gap-y-1"
            swatchFillOpacity={areaSwatchOpacity}
          />
        }
      />
    ) : null

  return (
    <ChartContainer
      config={config}
      className="h-full min-h-24 w-full"
      data-unknown-from={incompleteFrom ?? undefined}
    >
      {viz === "line" ? (
        <ComposedChart {...chartProps} data={thresholds.plotted}>
          {axes}
          {tooltip}
          {legend}
          {thresholds.nodes}
          {series.map((s, i) => (
            <Line
              key={s.key}
              dataKey={s.key}
              type="monotone"
              stroke={seriesColor(s, i)}
              strokeWidth={2}
              connectNulls={s.unit === "ratio"}
              isAnimationActive={entering}
              onAnimationEnd={entered}
              dot={s.unit === "ratio" ? { r: 2.5 } : false}
            />
          ))}
        </ComposedChart>
      ) : viz === "area" ? (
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
              stroke={seriesColor(s, i)}
              strokeWidth={1.5}
              fill={seriesColor(s, i)}
              fillOpacity={AREA_FILL_OPACITY}
              isAnimationActive={entering}
              onAnimationEnd={entered}
            />
          ))}
        </AreaChart>
      ) : (
        <ComposedChart {...chartProps} data={barData} stackOffset="sign">
          {axes}
          {tooltip}
          {legend}
          {series.map((s, i) => (
            <Bar
              key={s.key}
              dataKey={s.key}
              stackId={stackOf(s)}
              fill={seriesColor(s, i)}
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
