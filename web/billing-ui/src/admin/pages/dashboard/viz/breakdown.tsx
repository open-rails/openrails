// Breakdown and tabular visualizations: Breakdown (total or per-product list),
// Donut (proportional slices), Funnel (ordered conversion steps), and Table.
import * as React from "react"
import { Cell, Pie, PieChart } from "recharts"

import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
} from "#orba/components/ui/chart"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"
import { cn } from "#orba/lib/utils"

import {
  chartColor,
  donutSlices,
  formatBucket,
  formatMeasure,
  funnelSteps,
  indexColumns,
  isProductDim,
  rowCurrency,
  type DonutSlice,
} from "../lib"
import { productLines, productName, type ShownProduct } from "../products"
import type { Registry } from "../registry"
import { useUnits } from "../units"
import {
  buildChartConfig,
  Empty,
  Headline,
  humanizeColumn,
  MetricTooltip,
  orderSeriesGroups,
  perProductSplit,
  ProductList,
  productSeries,
  seriesColor,
  unnamed,
  useDimLabel,
  usePlanLabels,
  usePSPKeys,
} from "./shared"

export function BreakdownViz({
  result,
  products,
}: {
  result: MetricsResult
  products?: ShownProduct[]
}) {
  const idx = indexColumns(result.columns)
  const measure = idx.measures[0]
  if (!measure) return <Empty label="No measure" />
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

export function DonutViz({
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
  const { columns, rows } = result
  const idx = indexColumns(columns)
  const primary = idx.measures[0]
  const pspKey = usePSPKeys(idx.dims.some((d) => d.name === "psp"))
  const planLabel = usePlanLabels(
    idx.dims.some(
      (d) =>
        d.name === "plan" || d.name === "from_plan" || d.name === "to_plan"
    )
  )
  const label = useDimLabel(products, pspKey, planLabel)
  const groups = React.useMemo(() => {
    const split = perProductSplit(columns, registry)
    const slices = donutSlices(
      { columns, rows },
      currency,
      split === "apart" ? unnamed(label) : label
    )
    const drawn = productSeries(slices, split, products)
    return orderSeriesGroups(drawn, split === "apart", products)
  }, [columns, rows, currency, label, registry, products])
  if (!primary) return <Empty label="No measure" />
  if (groups.length === 0) return <Empty label="No data in range" />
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
  const config = buildChartConfig(slices)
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
            isAnimationActive={false}
            stroke="var(--card)"
            strokeWidth={2}
          >
            {slices.map((slice, i) => (
              <Cell key={slice.key} fill={seriesColor(slice, i)} />
            ))}
          </Pie>
        </PieChart>
      </ChartContainer>
    </section>
  )
})

export function FunnelViz({
  result,
  query,
  registry,
}: {
  result: MetricsResult
  query?: QueryMetricsParams
  registry: Registry
}) {
  const dim = indexColumns(result.columns).dims.find(
    (d) => d.name !== "currency"
  )
  const order = dim
    ? (registry.values(query?.measures ?? [], dim.name) ?? [])
    : []
  const steps = funnelSteps(result, order)
  if (steps.length === 0 || steps[0].value === 0)
    return <Empty label="No data in range" />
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

export function TableViz({
  result,
  currency: fallback,
  products,
}: {
  result: MetricsResult
  currency?: string
  products?: ShownProduct[]
}) {
  const units = useUnits()
  const pspKey = usePSPKeys(result.columns.some((c) => c.name === "psp"))
  const planLabel = usePlanLabels(
    result.columns.some(
      (c) =>
        c.name === "plan" || c.name === "from_plan" || c.name === "to_plan"
    )
  )
  const dimLabel = useDimLabel(products, pspKey, planLabel)
  const idx = indexColumns(result.columns)
  if (result.rows.length === 0) return <Empty label="No data in range" />
  return (
    <div className="h-full overflow-auto [&>[data-slot=table-container]]:overflow-visible">
      <Table>
        <TableHeader className="sticky top-0 z-10 bg-card [&_th]:bg-card">
          <TableRow className="hover:bg-transparent">
            {result.columns.map((c) => (
              <TableHead
                key={c.name}
                title={
                  c.name === "issuer_discretion_decline_rate"
                    ? "Issuer + Fraud declines as a share of issuer-answered charges."
                    : undefined
                }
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
                else if (
                  (c.name === "plan" ||
                    c.name === "from_plan" ||
                    c.name === "to_plan" ||
                    c.name === "card_brand") &&
                  cell
                )
                  rendered = dimLabel(c.name, cell)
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
