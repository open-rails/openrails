// Time-series chart primitive: line, area (signed stacked), and bar (signed
// stacked with net overlay line), with threshold bands and incomplete-data hatching.
import * as React from "react"
import {
  Area,
  AreaChart,
  Bar,
  CartesianGrid,
  ComposedChart,
  LabelList,
  Line,
  Rectangle,
  ReferenceArea,
  ReferenceLine,
  XAxis,
  YAxis,
  type BarShapeProps,
} from "recharts"

import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
} from "#orba/components/ui/chart"
import type { MetricsResult } from "#orba/lib/api/metrics"
import { addDecimals } from "#orba/lib/format"

import {
  firstStaleBucketIndex,
  isSnapshotOnly,
  splitSeriesTail,
  tailKey,
  trailingIncomplete,
  trailingIncompleteIndex,
} from "../incomplete"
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
  usePlanLabels,
  usePSPKeys,
} from "./shared"

type NetSeries = PivotSeries & { parts: PivotSeries[] }

// Shared fill opacity for stacked area bands, legend swatches, and tooltip
// swatches so every band (including Unknown grey) visually matches its key in
// both light and dark modes.
export const AREA_FILL_OPACITY = 0.55

export { firstStaleBucketIndex, trailingIncompleteIndex }

// incompleteOverlayMode chooses between a vertical dashed ReferenceLine for a
// single final incomplete bucket (preventing a towering full-height phantom bar
// on bar charts) and a subtle background ReferenceArea for multi-bucket tails.
export function incompleteOverlayMode(
  incompleteIndex: number,
  dataLength: number
): "none" | "line" | "area" {
  if (incompleteIndex < 0 || dataLength === 0) return "none"
  return incompleteIndex === dataLength - 1 ? "line" : "area"
}

// snapshotLineDomain fits a padded, clean-step [low, high] Y-axis domain for
// snapshot balance line charts (such as MRR or Members) so modest movements
// over a large balance are not flattened into a straight line against 0.
export function snapshotLineDomain(
  data: Record<string, number | string | null>[],
  keys: string[]
): [number, number] | undefined {
  let min = Infinity
  let max = -Infinity
  for (const row of data) {
    for (const key of keys) {
      const v = row[key]
      if (typeof v === "number" && Number.isFinite(v)) {
        if (v < min) min = v
        if (v > max) max = v
      }
    }
  }
  if (!Number.isFinite(min) || !Number.isFinite(max)) return undefined
  if (min === 0 && max === 0) return [0, 1]
  if (min === max) {
    const pad = Math.abs(min) * 0.05
    const step = 10 ** Math.floor(Math.log10(Math.max(pad, 1)))
    const low = Math.floor((min - pad) / step) * step
    const high = Math.ceil((max + pad) / step) * step
    return [min >= 0 ? Math.max(0, low) : low, high]
  }
  const span = max - min
  const pad = span * 0.15
  const step = 10 ** Math.floor(Math.log10(Math.max(span / 2, 1e-6)))
  const rawLow = min >= 0 ? Math.max(0, min - pad) : min - pad
  const low = Math.floor(rawLow / step) * step
  const high = Math.ceil((max + pad) / step) * step
  return [min >= 0 ? Math.max(0, low) : low, high]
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
              color: "var(--foreground)",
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
  isForecast = false,
}: {
  viz: "line" | "area" | "bar"
  result: MetricsResult
  currency?: string
  label?: string
  products?: ShownProduct[]
  registry: Registry
  isForecast?: boolean
}) {
  const drawn = useDrawn(result)
  const pspKey = usePSPKeys(drawn.columns.some((c) => c.name === "psp"))
  const planLabel = usePlanLabels(
    drawn.columns.some(
      (c) =>
        c.name === "plan" || c.name === "from_plan" || c.name === "to_plan"
    )
  )
  const dimLabel = useDimLabel(products, pspKey, planLabel)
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
    return <Empty label="No data in range" />
  if (groups.length === 1)
    return (
      <TimeSeriesChart
        viz={viz}
        data={data}
        series={series}
        registry={registry}
        rangeEnd={drawn.range.to}
        incompleteFrom={drawn.known_through}
        grain={drawn.grain}
        timeZone={drawn.timezone}
        isForecast={isForecast}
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
              grain={drawn.grain}
              timeZone={drawn.timezone}
              isForecast={isForecast}
            />
          </div>
        </section>
      ))}
    </div>
  )
}

function barShape(color: string, incompleteIndex: number) {
  return (props: BarShapeProps) => {
    const isIncomplete = props.index >= incompleteIndex
    return (
      <Rectangle
        x={props.x}
        y={props.y}
        width={props.width}
        height={props.height}
        radius={props.radius}
        fill={props.fill}
        fillOpacity={isIncomplete ? 0.35 : 1}
        stroke={isIncomplete ? color : undefined}
        strokeOpacity={isIncomplete ? 0.75 : undefined}
        strokeDasharray={isIncomplete ? "3 2" : undefined}
        strokeWidth={isIncomplete ? 1 : undefined}
      />
    )
  }
}

const TimeSeriesChart = React.memo(function TimeSeriesChart({
  viz,
  data,
  series,
  registry,
  rangeEnd,
  incompleteFrom,
  grain,
  timeZone,
  isForecast = false,
}: Pivoted & {
  viz: "line" | "area" | "bar"
  registry: Registry
  rangeEnd?: string
  incompleteFrom?: string | null
  grain?: string
  timeZone?: string
  isForecast?: boolean
}) {
  const units = useUnits()
  const hatchId = `incomplete-hatch-${React.useId().replace(/[^a-zA-Z0-9_-]/g, "")}`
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

  const measures = React.useMemo(
    () => [...new Set(series.map((s) => s.measure))],
    [series]
  )
  const incomplete = React.useMemo(
    () =>
      trailingIncomplete(data, {
        incompleteFrom,
        rangeEnd,
        grain,
        timeZone,
        measures,
        registry,
        isForecast,
      }),
    [
      data,
      incompleteFrom,
      rangeEnd,
      grain,
      timeZone,
      measures,
      registry,
      isForecast,
    ]
  )
  const incompleteIndex = incomplete.index
  const staleBucketFromMs =
    incomplete.staleIndex >= 0
      ? Date.parse(String(data[incomplete.staleIndex].bucketISO ?? ""))
      : null
  const inProgressBucketFromMs =
    incomplete.inProgressIndex >= 0
      ? Date.parse(String(data[incomplete.inProgressIndex].bucketISO ?? ""))
      : null

  const lineData = React.useMemo(
    () =>
      viz === "line" && incompleteIndex >= 0
        ? splitSeriesTail(
            thresholds.plotted,
            series.map((s) => ({
              key: s.key,
              connectNulls: s.unit === "ratio",
            })),
            incompleteIndex
          )
        : thresholds.plotted,
    [viz, thresholds.plotted, series, incompleteIndex]
  )
  const areaData = React.useMemo(
    () =>
      viz === "area" && incompleteIndex >= 0
        ? splitSeriesTail(
            data,
            series.map((s) => ({ key: s.key })),
            incompleteIndex
          )
        : data,
    [viz, data, series, incompleteIndex]
  )
  const barChartData = React.useMemo(
    () =>
      viz === "bar" && incompleteIndex >= 0 && nets.length > 0
        ? splitSeriesTail(
            barData,
            nets.map((n) => ({ key: n.key })),
            incompleteIndex
          )
        : barData,
    [viz, barData, nets, incompleteIndex]
  )

  const chartProps = {
    data,
    margin: {
      left: 4,
      right: 4,
      top: thresholds.hasLevels ? 16 : 4,
      bottom: 0,
    },
  }
  const overlayMode = incompleteOverlayMode(incompleteIndex, data.length)
  const hatch =
    overlayMode === "line" ? (
      <ReferenceLine
        x={data[incompleteIndex].bucket as string}
        stroke="var(--muted-foreground)"
        strokeOpacity={0.65}
        strokeDasharray="3 3"
        ifOverflow="extendDomain"
      />
    ) : overlayMode === "area" ? (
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
              fillOpacity={0.35}
            />
            <line
              x1="0"
              y1="0"
              x2="0"
              y2="6"
              stroke="var(--muted-foreground)"
              strokeOpacity={0.85}
            />
          </pattern>
        </defs>
        <ReferenceArea
          x1={data[incompleteIndex].bucket as string}
          x2={data[data.length - 1].bucket as string}
          fill={`url(#${hatchId})`}
          fillOpacity={0.22}
          stroke="var(--muted-foreground)"
          strokeOpacity={0.22}
          strokeDasharray="3 3"
          ifOverflow="extendDomain"
        />
      </>
    ) : null
  const snapshotDomain =
    viz === "line" &&
    unit !== "ratio" &&
    !thresholds.hasLevels &&
    isSnapshotOnly(measures, registry)
      ? snapshotLineDomain(
          data,
          series.map((s) => s.key)
        )
      : undefined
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
            : snapshotDomain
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
          inProgressBucketFromMs={inProgressBucketFromMs}
          grain={grain}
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
      data-incomplete-from={
        incompleteIndex >= 0
          ? String(data[incompleteIndex].bucketISO ?? "")
          : undefined
      }
    >
      {viz === "line" ? (
        <ComposedChart {...chartProps} data={lineData}>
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
              isAnimationActive={false}
              dot={s.unit === "ratio" ? { r: 2.5 } : false}
            />
          ))}
          {incompleteIndex >= 0
            ? series.map((s, i) => (
                <Line
                  key={tailKey(s.key)}
                  dataKey={tailKey(s.key)}
                  type="monotone"
                  stroke={
                    series.length > 1
                      ? seriesColor(s, i)
                      : "var(--muted-foreground)"
                  }
                  strokeOpacity={series.length > 1 ? 0.55 : 0.7}
                  strokeWidth={2}
                  strokeDasharray="4 3"
                  connectNulls={s.unit === "ratio"}
                  isAnimationActive={false}
                  legendType="none"
                  dot={
                    s.unit === "ratio" || data.length === 1
                      ? { r: 2.5 }
                      : false
                  }
                />
              ))
            : null}
        </ComposedChart>
      ) : viz === "area" ? (
        <AreaChart {...chartProps} data={areaData} stackOffset="sign">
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
              isAnimationActive={false}
            />
          ))}
          {incompleteIndex >= 0
            ? series.map((s, i) => (
                <Area
                  key={tailKey(s.key)}
                  dataKey={tailKey(s.key)}
                  type="monotone"
                  stackId={`${stackOf(s)}:tail`}
                  stroke={seriesColor(s, i)}
                  strokeOpacity={0.65}
                  strokeWidth={1.5}
                  strokeDasharray="4 3"
                  fill={seriesColor(s, i)}
                  fillOpacity={AREA_FILL_OPACITY * 0.4}
                  isAnimationActive={false}
                  legendType="none"
                />
              ))
            : null}
        </AreaChart>
      ) : (
        <ComposedChart {...chartProps} data={barChartData} stackOffset="sign">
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
              shape={
                incompleteIndex >= 0
                  ? barShape(seriesColor(s, i), incompleteIndex)
                  : undefined
              }
              isAnimationActive={false}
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
              isAnimationActive={false}
            />
          ))}
          {incompleteIndex >= 0
            ? nets.map((n) => (
                <Line
                  key={tailKey(n.key)}
                  dataKey={tailKey(n.key)}
                  type="monotone"
                  stroke="var(--muted-foreground)"
                  strokeOpacity={0.7}
                  strokeWidth={1.5}
                  strokeDasharray="4 3"
                  dot={{
                    r: 2,
                    stroke: "var(--muted-foreground)",
                    fill: "var(--background)",
                  }}
                  isAnimationActive={false}
                  legendType="none"
                />
              ))
            : null}
        </ComposedChart>
      )}
    </ChartContainer>
  )
})
